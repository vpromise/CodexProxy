package translator

import (
	"context"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// CheckedRequestTransformContext receives request-scoped conversion policy.
type CheckedRequestTransformContext func(context.Context, string, []byte, bool) ([]byte, error)

// Registry manages translation functions across schemas.
type Registry struct {
	mu        sync.RWMutex
	requests  map[Format]map[Format]CheckedRequestTransformContext
	responses map[Format]map[Format]ResponseTransform
	hooks     PluginHooks
}

// NewRegistry constructs an empty translator registry.
func NewRegistry() *Registry {
	return &Registry{
		requests:  make(map[Format]map[Format]CheckedRequestTransformContext),
		responses: make(map[Format]map[Format]ResponseTransform),
	}
}

// Register stores request/response transforms between two formats.
func (r *Registry) Register(from, to Format, request RequestTransform, response ResponseTransform) {
	var checked CheckedRequestTransform
	if request != nil {
		checked = func(model string, body []byte, stream bool) ([]byte, error) { return request(model, body, stream), nil }
	}
	r.RegisterCheckedRequest(from, to, checked, response)
}

// RegisterCheckedRequest stores a converter that can reject unrepresentable input.
func (r *Registry) RegisterCheckedRequest(from, to Format, request CheckedRequestTransform, response ResponseTransform) {
	var fn CheckedRequestTransformContext
	if request != nil {
		fn = func(_ context.Context, model string, body []byte, stream bool) ([]byte, error) {
			return request(model, body, stream)
		}
	}
	r.RegisterCheckedRequestContext(from, to, fn, response)
}

// RegisterCheckedRequestContext registers a converter that needs request-scoped policy.
func (r *Registry) RegisterCheckedRequestContext(from, to Format, request CheckedRequestTransformContext, response ResponseTransform) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.requests[from]; !ok {
		r.requests[from] = make(map[Format]CheckedRequestTransformContext)
	}
	if request != nil {
		r.requests[from][to] = request
	}

	if _, ok := r.responses[from]; !ok {
		r.responses[from] = make(map[Format]ResponseTransform)
	}
	r.responses[from][to] = response
}

// SetPluginHooks stores translator plugin hooks for this registry.
func (r *Registry) SetPluginHooks(hooks PluginHooks) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.hooks = hooks
}

// HasPluginHooks reports whether request or response translation hooks are installed.
func (r *Registry) HasPluginHooks() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hooks != nil
}

// TranslateRequest converts a payload between schemas, returning the original payload
// if no translator is registered. When falling back to the original payload, the
// "model" field is still updated to match the resolved model name so that
// client-side prefixes (e.g. "copilot/gpt-5-mini") are not leaked upstream.
func (r *Registry) TranslateRequest(from, to Format, model string, rawJSON []byte, stream bool) []byte {
	body, _ := r.TranslateRequestChecked(from, to, model, rawJSON, stream)
	return body
}

// TranslateRequestChecked retains normalization order and propagates conversion errors.
func (r *Registry) TranslateRequestChecked(from, to Format, model string, rawJSON []byte, stream bool) ([]byte, error) {
	return r.TranslateRequestCheckedContext(context.Background(), from, to, model, rawJSON, stream)
}

// TranslateRequestCheckedContext carries policy to the native converter.
// Plugin hooks retain their existing contexts and invocation order.
func (r *Registry) TranslateRequestCheckedContext(ctx context.Context, from, to Format, model string, rawJSON []byte, stream bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	var fn CheckedRequestTransformContext
	if byTarget, ok := r.requests[from]; ok {
		fn = byTarget[to]
	}
	hooks := r.hooks
	r.mu.RUnlock()

	body := rawJSON
	if fn != nil {
		summaryConfig := thinking.ExtractSummaryConfig(rawJSON, from.String())
		var errTranslate error
		body, errTranslate = fn(ctx, model, body, stream)
		body = thinking.ApplySummaryConfigForModel(body, to.String(), model, summaryConfig)
		if hasActiveRequestNormalizer(hooks) {
			// Request normalizers run after native translation and own the final
			// provider payload, including any summary field they remove.
			body = hooks.NormalizeRequest(context.Background(), from, to, model, body, stream)
		}
		// A target normalizer cannot prove recovery of an already-lost source turn.
		// Keep its conversion error; repaired working inputs and plugin fallback
		// translation are validated on their own paths.
		return body, errTranslate
	}

	if model != "" && gjson.GetBytes(body, "model").String() != model {
		if updated, err := sjson.SetBytes(body, "model", model); err != nil {
			log.Warnf("translator: failed to normalize model in request fallback: %v", err)
		} else {
			body = updated
		}
	}

	// Plugin request normalizers canonicalize the source before a plugin request
	// translator gets a chance to handle a missing native route. Extract summary
	// intent from that normalized source so a normalizer can remove or rewrite it.
	if hasActiveRequestNormalizer(hooks) {
		body = hooks.NormalizeRequest(context.Background(), from, to, model, body, stream)
	}
	if !hasActiveRequestTranslator(hooks) {
		return body, nil
	}
	summaryConfig := thinking.ExtractSummaryConfig(body, from.String())
	if translated, ok := hooks.TranslateRequest(context.Background(), from, to, model, body, stream); ok {
		body = thinking.ApplySummaryConfigForModel(translated, to.String(), model, summaryConfig)
	}
	return body, nil
}

// HasRequestTransformer indicates whether a request translator exists.
func (r *Registry) HasRequestTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.requests[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn != nil {
			return true
		}
	}
	return false
}

// HasResponseTransformer indicates whether a response translator exists.
func (r *Registry) HasResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && hasAnyResponseTransform(fn) {
			return true
		}
	}
	return false
}

// HasStreamResponseTransformer indicates whether a streaming response translator exists.
func (r *Registry) HasStreamResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn.Stream != nil {
			return true
		}
	}
	return false
}

// HasNonStreamResponseTransformer indicates whether a non-streaming response translator exists.
func (r *Registry) HasNonStreamResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn.NonStream != nil {
			return true
		}
	}
	return false
}

// TranslateStream applies the registered streaming response translator.
func (r *Registry) TranslateStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	r.mu.RLock()
	var stream ResponseStreamTransform
	if byTarget, ok := r.responses[to]; ok {
		stream = byTarget[from].Stream
	}
	hooks := r.hooks
	r.mu.RUnlock()

	body := rawJSON
	if hasActiveResponseBeforeNormalizer(hooks) {
		body = hooks.NormalizeResponseBefore(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, true)
	}

	var outputs [][]byte
	usedNativeTransform := false
	if stream != nil {
		usedNativeTransform = true
		outputs = stream(ctx, model, originalRequestRawJSON, requestRawJSON, body, param)
	} else if hasActiveResponseTranslator(hooks) {
		if translated, ok := hooks.TranslateResponse(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, true); ok {
			outputs = [][]byte{translated}
		}
	}
	if outputs == nil && !usedNativeTransform {
		outputs = [][]byte{body}
	}
	if hasActiveResponseAfterNormalizer(hooks) {
		for i, output := range outputs {
			outputs[i] = hooks.NormalizeResponseAfter(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, output, true)
		}
	}
	return outputs
}

// TranslateNonStream applies the registered non-stream response translator.
func (r *Registry) TranslateNonStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	r.mu.RLock()
	var fn ResponseTransform
	if byTarget, ok := r.responses[to]; ok {
		fn = byTarget[from]
	}
	hooks := r.hooks
	r.mu.RUnlock()

	body := rawJSON
	if hasActiveResponseBeforeNormalizer(hooks) {
		body = hooks.NormalizeResponseBefore(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false)
	}
	if fn.NonStream != nil {
		body = fn.NonStream(ctx, model, originalRequestRawJSON, requestRawJSON, body, param)
	} else if hasActiveResponseTranslator(hooks) {
		if translated, ok := hooks.TranslateResponse(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false); ok {
			body = translated
		}
	}
	if hasActiveResponseAfterNormalizer(hooks) {
		body = hooks.NormalizeResponseAfter(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false)
	}
	return body
}

// HasTokenCountTransformer reports whether a token-count handler is registered.
func (r *Registry) HasTokenCountTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.responses[to][from].TokenCount != nil
}

// HasTokenCountTransformer checks the default registry without invoking a handler.
func HasTokenCountTransformer(from, to Format) bool {
	return defaultRegistry.HasTokenCountTransformer(from, to)
}

// TranslateTokenCount applies the registered token count response translator.
func (r *Registry) TranslateTokenCount(ctx context.Context, from, to Format, count int64, rawJSON []byte) []byte {
	r.mu.RLock()
	var tokenCount ResponseTokenCountTransform
	if byTarget, ok := r.responses[to]; ok {
		tokenCount = byTarget[from].TokenCount
	}
	r.mu.RUnlock()

	if tokenCount != nil {
		return tokenCount(ctx, count)
	}
	return rawJSON
}

var defaultRegistry = NewRegistry()

// Default exposes the package-level registry for shared use.
func Default() *Registry {
	return defaultRegistry
}

// Register attaches transforms to the default registry.
func Register(from, to Format, request RequestTransform, response ResponseTransform) {
	defaultRegistry.Register(from, to, request, response)
}

// SetPluginHooks stores plugin hooks on the default registry.
func SetPluginHooks(hooks PluginHooks) {
	defaultRegistry.SetPluginHooks(hooks)
}

// HasPluginHooks reports whether hooks are installed on the default registry.
func HasPluginHooks() bool {
	return defaultRegistry.HasPluginHooks()
}

// TranslateRequest is a helper on the default registry.
func TranslateRequest(from, to Format, model string, rawJSON []byte, stream bool) []byte {
	return defaultRegistry.TranslateRequest(from, to, model, rawJSON, stream)
}

// HasRequestTransformer inspects the default registry.
func HasRequestTransformer(from, to Format) bool {
	return defaultRegistry.HasRequestTransformer(from, to)
}

// HasResponseTransformer inspects the default registry.
func HasResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasResponseTransformer(from, to)
}

// HasStreamResponseTransformer inspects the default registry for a streaming response translator.
func HasStreamResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasStreamResponseTransformer(from, to)
}

// HasNonStreamResponseTransformer inspects the default registry for a non-streaming response translator.
func HasNonStreamResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasNonStreamResponseTransformer(from, to)
}

// TranslateStream is a helper on the default registry.
func TranslateStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	return defaultRegistry.TranslateStream(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, rawJSON, param)
}

// TranslateNonStream is a helper on the default registry.
func TranslateNonStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	return defaultRegistry.TranslateNonStream(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, rawJSON, param)
}

// TranslateTokenCount is a helper on the default registry.
func TranslateTokenCount(ctx context.Context, from, to Format, count int64, rawJSON []byte) []byte {
	return defaultRegistry.TranslateTokenCount(ctx, from, to, count, rawJSON)
}

func hasAnyResponseTransform(fn ResponseTransform) bool {
	return fn.Stream != nil || fn.NonStream != nil || fn.TokenCount != nil
}

// TranslateRequestChecked uses the default registry without losing request errors.
func TranslateRequestChecked(from, to Format, model string, body []byte, stream bool) ([]byte, error) {
	return defaultRegistry.TranslateRequestChecked(from, to, model, body, stream)
}

func hasActiveRequestNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalRequestPluginHooks); ok {
		return opt.HasActiveRequestNormalizer()
	}
	return true
}

func hasActiveRequestTranslator(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalRequestPluginHooks); ok {
		return opt.HasActiveRequestTranslator()
	}
	return true
}

func hasActiveResponseBeforeNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseBeforeNormalizer()
	}
	return true
}

func hasActiveResponseTranslator(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseTranslator()
	}
	return true
}

func hasActiveResponseAfterNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseAfterNormalizer()
	}
	return true
}
