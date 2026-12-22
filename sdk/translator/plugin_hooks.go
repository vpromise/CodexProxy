package translator

import "context"

// PluginHooks defines optional translator extension hooks provided by plugins.
type PluginHooks interface {
	NormalizeRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) []byte
	TranslateRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) ([]byte, bool)
	NormalizeResponseBefore(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte
	TranslateResponse(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) ([]byte, bool)
	NormalizeResponseAfter(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte
}

// OptionalRequestPluginHooks lets hosts skip inactive request stages.
type OptionalRequestPluginHooks interface {
	HasActiveRequestNormalizer() bool
	HasActiveRequestTranslator() bool
}

// OptionalResponsePluginHooks lets hosts skip inactive response stages.
type OptionalResponsePluginHooks interface {
	HasActiveResponseBeforeNormalizer() bool
	HasActiveResponseTranslator() bool
	HasActiveResponseAfterNormalizer() bool
}
