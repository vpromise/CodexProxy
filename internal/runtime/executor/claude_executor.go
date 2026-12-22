package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/claudereplay"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v7/internal/signature"
	chatclaude "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/claude/openai/chat-completions"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ClaudeExecutor handles Anthropic Claude over the messages API.
// If api_key is unavailable on auth, it falls back to legacy via ClientAdapter.
type ClaudeExecutor struct {
	cfg                       *config.Config
	threadBetas               *helps.ClaudeThreadBetaStore
	threadAliases             *helps.ClaudeThreadAliasStore
	responsesReplay           *claudereplay.Store
	requestLogProvider        string
	upstreamModelNormalizer   func(string) string
	oauthProfileFetcher       claudeOAuthProfileFetcher
	accountProfileCache       claudeAccountProfileCache
	nativeCompatibilityNotice sync.Once
}

func isClaudeMessagesAPIKey(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.AuthKind() != cliproxyauth.AuthKindAPIKey {
		return false
	}
	key := strings.TrimSpace(auth.Attributes[cliproxyauth.AttributeAPIKey])
	return key != "" && !isClaudeOAuthToken(key)
}

// A key or an authorized pool can opt into the native body contract.
// The instance-wide switch retains precedence when enabled.
func (e *ClaudeExecutor) useNativeMessages(ctx context.Context, eligible bool, auth *cliproxyauth.Auth) bool {
	if !eligible {
		return false
	}
	if e.cfg == nil || !e.cfg.ClaudeCode.NativeAPICompatibility {
		return cliproxyauth.AccessScopeFromContext(ctx).PreservesClaudeBody(auth) ||
			(isClaudeMessagesAPIKey(auth) && auth.Attributes["preserve_native_body"] == "true")
	}
	e.nativeCompatibilityNotice.Do(func() {
		log.Info("claude-code.native-api-compatibility is active for native Messages and count_tokens. Legacy credential cloaking options, including always and strict-mode, do not apply to these requests")
	})
	return true
}

// Custom native Messages share the caller-owned body contract only. The origin
// still determines credential handling, upstream capabilities and token counting.
func (e *ClaudeExecutor) customNativeMessages(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, from sdktranslator.Format, baseURL string) bool {
	return from == sdktranslator.FormatClaude && !isAnthropicUpstreamBase(baseURL) &&
		isClaudeMessagesAPIKey(auth) && e.useNativeMessages(ctx, !helps.APIKeyModelIsCompat(req), auth)
}

type claudeOAuthCancellationError struct {
	cause error
}

func (e *claudeOAuthCancellationError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *claudeOAuthCancellationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *claudeOAuthCancellationError) IsRequestScoped() bool {
	return e != nil
}

func newClaudeOAuthCancellationError(ctx context.Context, oauth bool, err error) error {
	if !oauth {
		return nil
	}
	cause := err
	if ctx != nil && ctx.Err() != nil {
		cause = ctx.Err()
	}
	if !errors.Is(cause, context.Canceled) {
		return nil
	}
	return &claudeOAuthCancellationError{cause: cause}
}

func shouldSanitizeClaudeMessagesForUpstream(baseModel string) bool {
	return sigcompat.SignatureProviderFromModelName(baseModel) == sigcompat.SignatureProviderClaude
}

func sanitizeClaudeMessagesForClaudeUpstreamWithDebug(ctx context.Context, body []byte, baseModel string, preserveEmptyThinkingBlocks ...bool) []byte {
	sanitized := body
	preserveEmpty := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if shouldSanitizeClaudeMessagesForUpstream(baseModel) || preserveEmpty {
		var report sigcompat.SignatureSanitizeReport
		sanitized, report = sigcompat.SanitizeClaudeMessagesForClaudeUpstream(body, baseModel, preserveEmptyThinkingBlocks...)
		logClaudeSignatureSanitizeReport(ctx, baseModel, report)
	}
	return helps.NormalizeClaudeToolCallIDs(sanitizeClaudeWebSearchDomains(sanitized))
}

// limitClaudeCallerCache compares breakpoints after applying the same
// deterministic tool repairs as dispatch. Otherwise an adjusted ID, model
// suffix or empty domain list makes the caller's own block look injected.
// Only the comparison copy is normalized. Never copy marks by position or
// restore blocks removed by payload rules.
func limitClaudeCallerCache(original, body []byte) ([]byte, error) {
	if bytes.Contains(original, []byte("cache_control")) || bytes.Contains(original, []byte(`\u`)) {
		original = helps.NormalizeClaudeAdvisorToolModels(original)
		original = sanitizeClaudeWebSearchDomains(original)
		original = helps.NormalizeClaudeToolCallIDs(original)
	}
	return helps.LimitClaudeCacheControls(original, body)
}

// sanitizeClaudeWebSearchDomains removes empty allowed_domains/blocked_domains
// arrays from built-in web_search tools. Some clients (e.g. litellm) emit an
// empty array instead of omitting the field, and Anthropic rejects it with
// "Empty list of domains is ambiguous. Provide at least one domain or null.".
// Deleting the key is equivalent to leaving it unset.
func sanitizeClaudeWebSearchDomains(body []byte) []byte {
	tools := gjson.GetBytes(body, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return body
	}
	tools.ForEach(func(index, tool gjson.Result) bool {
		if !strings.HasPrefix(tool.Get("type").String(), "web_search_") {
			return true
		}
		for _, field := range []string{"allowed_domains", "blocked_domains"} {
			value := tool.Get(field)
			if value.Exists() && value.IsArray() && len(value.Array()) == 0 {
				path := fmt.Sprintf("tools.%d.%s", index.Int(), field)
				if updated, errDelete := sjson.DeleteBytes(body, path); errDelete == nil {
					body = updated
				}
			}
		}
		return true
	})
	return body
}

func logClaudeSignatureSanitizeReport(ctx context.Context, baseModel string, report sigcompat.SignatureSanitizeReport) {
	if report.DroppedBlocks == 0 && report.DroppedSignatures == 0 && report.ReplacedSignatures == 0 {
		return
	}

	fields := log.Fields{
		"component":           "signature_sanitizer",
		"executor":            "claude",
		"action":              "sanitize_claude_messages",
		"target_provider":     string(report.TargetProvider),
		"target_model":        baseModel,
		"preserved":           report.Preserved,
		"dropped_blocks":      report.DroppedBlocks,
		"dropped_signatures":  report.DroppedSignatures,
		"replaced_signatures": report.ReplacedSignatures,
	}
	if len(report.Decisions) > 0 {
		decision := report.Decisions[0]
		fields["first_block_kind"] = string(decision.BlockKind)
		fields["first_detected_provider"] = string(decision.DetectedProvider)
		fields["first_reason"] = decision.Reason
	}

	helps.LogWithRequestID(ctx).WithFields(fields).Debug("claude executor: sanitized signature history before upstream")
}

// Anthropic-compatible upstreams may reject or even crash when Claude models
// omit max_tokens. Prefer registered model metadata before using a fallback.
const defaultModelMaxTokens = 1024

func NewClaudeExecutor(cfg *config.Config) *ClaudeExecutor {
	return &ClaudeExecutor{cfg: cfg, threadBetas: &helps.ClaudeThreadBetaStore{}, threadAliases: &helps.ClaudeThreadAliasStore{}}
}

func NewClaudeExecutorWithResponsesReplay(cfg *config.Config, replay *claudereplay.Store) *ClaudeExecutor {
	exec := NewClaudeExecutor(cfg)
	exec.responsesReplay = replay
	return exec
}

var claudeThreadStoreInitMu sync.Mutex

func (e *ClaudeExecutor) threadStores() (*helps.ClaudeThreadBetaStore, *helps.ClaudeThreadAliasStore) {
	claudeThreadStoreInitMu.Lock()
	defer claudeThreadStoreInitMu.Unlock()
	if e.threadBetas == nil {
		e.threadBetas = &helps.ClaudeThreadBetaStore{}
	}
	if e.threadAliases == nil {
		e.threadAliases = &helps.ClaudeThreadAliasStore{}
	}
	return e.threadBetas, e.threadAliases
}

// WithConfig retains Thread state during executor rebinding. The profile cache
// contains sync.Once and must never be copied after first use.
func (e *ClaudeExecutor) WithConfig(cfg *config.Config) *ClaudeExecutor {
	betas, aliases := e.threadStores()
	return &ClaudeExecutor{cfg: cfg, threadBetas: betas, threadAliases: aliases, responsesReplay: e.responsesReplay, requestLogProvider: e.requestLogProvider, upstreamModelNormalizer: e.upstreamModelNormalizer, oauthProfileFetcher: e.oauthProfileFetcher}
}

func (e *ClaudeExecutor) claudeThreadScope(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseURL string) string {
	identity := cliproxyauth.AccountIdentity(auth)
	if identity == "" {
		identity, _ = claudeCreds(auth)
	}
	if auth != nil {
		identity = fmt.Sprintf("%s\x00%s\x00%d", identity, auth.ID, auth.RegistrationEpoch)
	}
	raw := e.upstreamRequestLogProvider() + "\x00" + req.Model + "\x00" + strings.TrimRight(baseURL, "/") + "\x00" + identity + "\x00" + cliproxyauth.ClaudeThreadScope(ctx, req, opts)
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func (e *ClaudeExecutor) prepareClaudeThreadBetas(ctx context.Context, request *http.Request, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, body []byte, extraBetas []string, incomingHeaders http.Header, touched map[string]bool, scope string, cloaked bool, aliases map[string]string) (*helps.ClaudeThreadBetaRequest, error) {
	if !gjson.GetBytes(body, "thread").IsObject() {
		return nil, nil
	}
	apiKey, _ := claudeCreds(auth)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)
	customBetas := map[string]string{}
	if auth != nil {
		for name, value := range auth.Attributes {
			if strings.EqualFold(name, "header:Anthropic-Beta") {
				customBetas[name] = value
			}
		}
	}
	rawPolicy, _ := json.Marshal([]any{cloaked, fp.UseOAuthBetas, fp.MCPAlias, customBetas})
	digest := sha256.Sum256(rawPolicy)
	payloadConfigured := false
	for path := range touched {
		if path == "betas" || strings.HasPrefix(path, "betas.") {
			payloadConfigured = true
		}
	}
	independent := claudeRequestedBetas(strings.Join(helps.HeaderValuesCaseInsensitive(incomingHeaders, "Anthropic-Beta"), ","), nil)
	actual := claudeRequestedBetas(strings.Join(helps.HeaderValuesCaseInsensitive(request.Header, "Anthropic-Beta"), ","), nil)
	bodyBetas := make([]string, 0, len(extraBetas))
	for _, beta := range extraBetas {
		beta = strings.TrimSpace(beta)
		credentialBeta := fp.UseOAuthBetas && (beta == claudeOAuthBeta || beta == claudeExtendedCacheTTLBeta)
		if actual[beta] && !independent[beta] && !credentialBeta {
			bodyBetas = append(bodyBetas, beta)
			independent[beta] = true
		}
	}
	store, aliasStore := e.threadStores()
	state, found, errBind := store.Bind(ctx, scope, gjson.GetBytes(body, "thread.previous_message_id").String(), request.Header, helps.ClaudeThreadBetaPolicy{Fingerprint: hex.EncodeToString(digest[:]), BodyBetas: strings.Join(bodyBetas, ","), PayloadConfigured: payloadConfigured})
	if errBind != nil {
		return nil, errBind
	}
	if !found {
		return nil, helps.ClaudeThreadBetaConflictError{}
	}
	declared := claudeRequestedBetas(strings.Join(helps.HeaderValuesCaseInsensitive(request.Header, "Anthropic-Beta"), ","), nil)
	for beta, needed := range map[string]bool{
		claudeFastModeBeta:         strings.EqualFold(gjson.GetBytes(body, "speed").String(), "fast"),
		claudeAdvisorToolBeta:      claudeBodyHasAdvisorTool(body),
		claudeThinkingBindingBeta:  gjson.GetBytes(body, "thinking.block_binding").Exists(),
		claudeExtendedCacheTTLBeta: helps.ClaudePayloadHas1hTTL(body),
	} {
		if needed && !declared[beta] {
			return nil, helps.ClaudeThreadBetaConflictError{}
		}
	}
	selected, _ := opts.Metadata[cliproxyexecutor.SelectedAuthMetadataKey].(string)
	ownerScope := cliproxyauth.ClaudeThreadScope(ctx, req, opts)
	state.OnCommit(func(messageID string) {
		if cloaked && fp.MCPAlias {
			aliasStore.Save(scope, messageID, aliases)
		}
		if auth != nil && selected == auth.ID && selected != "" && e.upstreamRequestLogProvider() == "claude" {
			cliproxysession.RememberClaudeThreadAuth(ownerScope, messageID, selected)
		}
	})
	return state, nil
}

func (e *ClaudeExecutor) Identifier() string { return "claude" }

func (e *ClaudeExecutor) toolSchemaNormalizationTarget(preserveSchema bool) string {
	if preserveSchema {
		return ""
	}
	return e.Identifier()
}

func (e *ClaudeExecutor) upstreamRequestLogProvider() string {
	if provider := strings.TrimSpace(e.requestLogProvider); provider != "" {
		return provider
	}
	return e.Identifier()
}

func (e *ClaudeExecutor) upstreamModel(baseModel string) string {
	if e.upstreamModelNormalizer != nil {
		return e.upstreamModelNormalizer(baseModel)
	}
	return baseModel
}

func (e *ClaudeExecutor) restoreResponseModel(payload []byte, model string) []byte {
	if e.upstreamModelNormalizer == nil || strings.TrimSpace(model) == "" {
		return payload
	}
	return restoreClaudeResponseModel(payload, model)
}

func restoreClaudeResponseModel(payload []byte, model string) []byte {
	if updated, changed := setClaudeResponseModel(payload, model); changed {
		return updated
	}

	trimmed := bytes.TrimSpace(payload)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return payload
	}
	dataIndex := bytes.Index(payload, []byte("data:"))
	if dataIndex < 0 {
		return payload
	}
	rawJSON := bytes.TrimSpace(payload[dataIndex+len("data:"):])
	updated, changed := setClaudeResponseModel(rawJSON, model)
	if !changed {
		return payload
	}
	rebuilt := make([]byte, 0, dataIndex+len("data: ")+len(updated))
	rebuilt = append(rebuilt, payload[:dataIndex]...)
	rebuilt = append(rebuilt, []byte("data: ")...)
	rebuilt = append(rebuilt, updated...)
	return rebuilt
}

func setClaudeResponseModel(payload []byte, model string) ([]byte, bool) {
	if !gjson.ValidBytes(payload) {
		return payload, false
	}
	updated := payload
	changed := false
	for _, path := range []string{"model", "message.model"} {
		if !gjson.GetBytes(updated, path).Exists() {
			continue
		}
		next, errSet := sjson.SetBytes(updated, path, model)
		if errSet != nil {
			continue
		}
		updated = next
		changed = true
	}
	return updated, changed
}

// PrepareRequest injects Claude credentials into the outgoing HTTP request.
func (e *ClaudeExecutor) PrepareRequest(req *http.Request, auth *cliproxyauth.Auth) error {
	if req == nil {
		return nil
	}
	apiKey, _ := claudeCreds(auth)
	useAPIKey := auth != nil && (auth.AuthKind() == cliproxyauth.AuthKindAPIKey || (auth.Attributes != nil && strings.TrimSpace(auth.Attributes["api_key"]) != ""))
	isAnthropicBase := isAnthropicUpstreamURL(req.URL)
	if strings.TrimSpace(apiKey) != "" {
		if isAnthropicBase && useAPIKey {
			req.Header.Del("Authorization")
			req.Header.Set("x-api-key", apiKey)
		} else {
			req.Header.Del("x-api-key")
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	} else {
		req.Header.Del("Authorization")
		req.Header.Del("x-api-key")
	}
	var attrs map[string]string
	if auth != nil {
		attrs = auth.Attributes
	}
	util.ApplyCustomHeadersFromAttrs(req, attrs)
	return nil
}

// HttpRequest injects Claude credentials into the request and executes it.
func (e *ClaudeExecutor) HttpRequest(ctx context.Context, auth *cliproxyauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, fmt.Errorf("claude executor: request is nil")
	}
	if ctx == nil {
		ctx = req.Context()
	}
	httpReq := req.WithContext(ctx)
	if err := e.PrepareRequest(httpReq, auth); err != nil {
		return nil, err
	}
	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	return httpClient.Do(httpReq)
}

// Strip only zero-length top-level text blocks on first-party Messages requests.
// Whitespace, nested tool input, signed thinking and caller payload overrides stay intact.
func stripEmptyAnthropicTextBlocks(body []byte, baseURL string) []byte {
	if !isAnthropicUpstreamBase(baseURL) || !bytes.Contains(body, []byte(`""`)) {
		return body
	}
	turns := util.ParseGJSONBytesNoCopy(body).Get("messages").Array()
	for i := len(turns) - 1; i >= 0; i-- {
		content := turns[i].Get("content")
		if !content.IsArray() || !strings.Contains(content.Raw, `""`) {
			continue
		}
		parts := content.Array()
		var empty []int
		for j, part := range parts {
			if part.Get("type").String() == "text" && part.Get("text").Raw == `""` {
				empty = append(empty, j)
			}
		}
		if len(empty) > 0 && len(empty) == len(parts) && turns[i].Get("role").String() == "assistant" {
			body, _ = sjson.DeleteBytes(body, fmt.Sprintf("messages.%d", i))
			continue
		}
		for j := len(empty) - 1; j >= 0; j-- {
			body, _ = sjson.DeleteBytes(body, fmt.Sprintf("messages.%d.content.%d", i, empty[j]))
		}
	}
	return body
}

// Pin placement before translating both copies of a Chat request. Strict
// cloaking must see every instruction in the top-level system field.
func (e *ClaudeExecutor) pinChatSystemPlacement(ctx context.Context, auth *cliproxyauth.Auth, from sdktranslator.Format, model string, policy claudeWirePolicy, settings claudeCloakSettings) context.Context {
	if from != sdktranslator.FormatOpenAI {
		return ctx
	}
	inPlace := policy.Cloak && !settings.strictMode && !rebuildMidSystemMessageEnabled(e.cfg, auth) && chatclaude.SupportsChatSystemTurns(model)
	return chatclaude.WithChatSystemPlacement(ctx, inPlace)
}
