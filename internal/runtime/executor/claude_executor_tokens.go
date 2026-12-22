package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (e *ClaudeExecutor) CountTokens(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	// Only Anthropic's first-party origin has the measured native count_tokens
	// contract. Every custom/third-party base URL keeps local estimation,
	// regardless of whether the credential is OAuth or an API key.
	if shouldUseClaudeUpstreamTokenCount(apiKey, baseURL) {
		return e.countTokensUpstream(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")

	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	customNative := e.customNativeMessages(ctx, auth, req, from, baseURL)
	// Local estimation has no upstream wire and keeps the original layout.
	ctx = e.pinChatSystemPlacement(ctx, auth, from, baseModel, claudeWirePolicy{}, claudeCloakSettings{})
	body, errTranslate := helps.TranslateRequestWithAPIKeyModelCompatibilityChecked(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req), e.toolSchemaNormalizationTarget(customNative))
	if errTranslate != nil {
		return cliproxyexecutor.Response{}, errTranslate
	}
	if customNative {
		original := opts.OriginalRequest
		if len(original) == 0 {
			original = req.Payload
		}
		if err := helps.ValidateNativeClaudePrompt(true, original, body); err != nil {
			return cliproxyexecutor.Response{}, err
		}
	}
	if !customNative || claudeModelHasThinkingSuffix(req, opts) {
		var errThinking error
		body, errThinking = applyClaudeRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier(), false)
		if errThinking != nil {
			return cliproxyexecutor.Response{}, errThinking
		}
	}
	if customNative {
		if err := helps.ValidateCustomClaudeTokenCount(e.upstreamModel(baseModel), body, resolveIncomingClaudeHeaders(ctx, opts.Headers), auth.Attributes); err != nil {
			return cliproxyexecutor.Response{}, err
		}
	} else {
		if rebuildMidSystemMessageEnabled(e.cfg, auth) {
			body = rebuildMidSystemMessagesToTopLevel(body)
		}
		body = helps.NormalizeClaudeAdvisorToolModels(body)
		body = sanitizeClaudeMessagesForClaudeUpstreamWithDebug(ctx, body, baseModel, helps.APIKeyModelIsCompat(req))
	}
	if errValidate := validateClaudeTokenCountRequest(body, !isAnthropicUpstreamBase(baseURL)); errValidate != nil {
		return cliproxyexecutor.Response{}, errValidate
	}

	// Custom API-key gateways without a native count_tokens contract continue to
	// use the local estimator without injecting generation-only CLI instructions.
	count, err := helps.CountClaudeInputTokens(body)
	if err != nil {
		return cliproxyexecutor.Response{}, fmt.Errorf("claude executor: token counting failed: %w", err)
	}

	usageJSON := []byte(fmt.Sprintf(`{"input_tokens":%d}`, count))
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, usageJSON)
	return cliproxyexecutor.Response{Payload: out}, nil
}

type claudeTokenCountValidationError struct {
	statusErr
}

func (claudeTokenCountValidationError) IsRequestScoped() bool {
	return true
}

func newClaudeTokenCountValidationError(message string) error {
	return claudeTokenCountValidationError{statusErr{code: http.StatusBadRequest, msg: message}}
}

func validateClaudeTokenCountRequest(body []byte, allowSystemRole bool) error {
	if !gjson.ValidBytes(body) {
		return newClaudeTokenCountValidationError("invalid Claude token count request JSON")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return newClaudeTokenCountValidationError("Claude token count request must be a JSON object")
	}
	messages := root.Get("messages")
	if !messages.IsArray() || len(messages.Array()) == 0 {
		return newClaudeTokenCountValidationError("Claude token count request messages must be a non-empty array")
	}
	for _, message := range messages.Array() {
		if !message.IsObject() {
			return newClaudeTokenCountValidationError("Claude token count request messages must contain objects")
		}
		role := message.Get("role").String()
		if role != "user" && role != "assistant" && !(allowSystemRole && role == "system") {
			if allowSystemRole {
				return newClaudeTokenCountValidationError("Claude token count request message role must be user, assistant, or system")
			}
			return newClaudeTokenCountValidationError("Claude token count request message role must be user or assistant")
		}
		content := message.Get("content")
		if content.Type == gjson.String {
			continue
		}
		if !content.IsArray() {
			return newClaudeTokenCountValidationError("Claude token count request message content must be a string or array")
		}
		for _, block := range content.Array() {
			if !block.IsObject() || block.Get("type").Type != gjson.String || block.Get("type").String() == "" {
				return newClaudeTokenCountValidationError("Claude token count request content blocks must be typed objects")
			}
		}
	}
	return nil
}

func shouldUseClaudeUpstreamTokenCount(apiKey, baseURL string) bool {
	return strings.TrimSpace(apiKey) != "" && isAnthropicUpstreamBase(baseURL)
}

// countTokensUpstream preserves Anthropic's native token-counting contract.
func (e *ClaudeExecutor) countTokensUpstream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := fmt.Sprintf("%s/v1/messages/count_tokens?beta=true", baseURL)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	originalPayload := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayload = opts.OriginalRequest
	}
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(ctx, opts.Headers, originalPayload, true, e.cfg)
	nativeAnthropic := from == to && isAnthropicUpstreamBase(baseURL)
	if from == to && auth != nil {
		req = helps.BindClaudeCatalogModel(req, auth, baseModel)
	}
	controls := e.callerClaudeMessageControls(ctx, auth, req, opts, originalPayload, nativeAnthropic, false)
	nativeWire, callerCache := controls.nativeWire, controls.callerCache
	usesNativeContract := nativeAnthropic && helps.ClaudeModelUsesNativeContract(req, upstreamModel)
	confirmedClaudeCode := claudeCodeDetection.Confirmed
	claudeSessionID := ""
	if fp.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequest(incomingHeaders, originalPayload, req.Payload, confirmedClaudeCode, opts.Metadata, req.Metadata)
	}
	// Use streaming translation to preserve function calling, except for claude.
	stream := from != to
	policy, settings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
	ctx = e.pinChatSystemPlacement(ctx, auth, from, upstreamModel, policy, settings)
	body, errTranslate := helps.TranslateRequestWithAPIKeyModelCompatibilityChecked(ctx, opts.Headers, e.cfg, from, to, baseModel, req.Payload, stream, helps.APIKeyModelIsCompat(req), e.toolSchemaNormalizationTarget(nativeWire || callerCache))
	if errTranslate != nil {
		return cliproxyexecutor.Response{}, errTranslate
	}
	body = helps.SetStringIfDifferent(body, "model", upstreamModel)
	if errThread := helps.ValidateClaudeThreadRequest(body, true); errThread != nil {
		return cliproxyexecutor.Response{}, errThread
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, originalPayload, body); errPrompt != nil {
		return cliproxyexecutor.Response{}, errPrompt
	}
	nativeThinkingWire := bytes.Clone(body)
	if controls.shouldApplyThinking() {
		var errThinking error
		body, errThinking = applyClaudeRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier(), nativeAnthropic)
		if errThinking != nil {
			return cliproxyexecutor.Response{}, errThinking
		}
	}
	if usesNativeContract {
		validation := claudeNativeValidationOptions(auth, incomingHeaders)
		validation.CountTokens = true
		if errValidate := controls.validateNativeClaudeMessages(originalPayload, body, req, upstreamModel, validation, nil); errValidate != nil {
			return cliproxyexecutor.Response{}, errValidate
		}
	}
	if nativeWire {
		body = helps.NormalizeClaudeAdvisorToolModels(body)
	} else if rebuildMidSystemMessageEnabled(e.cfg, auth) {
		body = rebuildMidSystemMessagesToTopLevel(body)
	}
	// Validate subsequent mutations against the cleaned, provider-ready prompt.
	body = stripEmptyAnthropicTextBlocks(body, baseURL)
	nativePrompt := body
	directAnthropic := isAnthropicUpstreamBase(baseURL)
	// Claude Code's count_tokens carries only model, messages and tools, so the
	// full Messages cloaking must not run here for any origin. Apply the parts
	// that still have to hold: relocate the caller's system prompt into messages
	// so its tokens stay counted, and obfuscate sensitive words exactly like the
	// Messages path.
	nativePrefix := nativeAnthropic && helps.ClaudeModelChecksThinkingPrefix(req, upstreamModel)
	cloaked := !nativeWire && policy.Cloak && !preserveClaudeCallerCache(body, policy, settings, nativePrefix, callerCache)
	nativePassthrough := confirmedClaudeCode && !cloaked
	body = restoreClaudeHelperOutputConfigIfEligible(nativeThinkingWire, body, req, opts, from.String(), to.String(), claudeCodeDetection, nativePassthrough)
	if usesNativeContract {
		body = controls.applyForcedToolPolicy(body, usesNativeContract, cloaked)
	}
	if cloaked {
		if !settings.strictMode {
			if errSystem := validateClaudeCallerSystemBlocks(gjson.GetBytes(body, "system")); errSystem != nil {
				return cliproxyexecutor.Response{}, errSystem
			}
		}
		body = relocateClaudeSystemPromptForCountTokensWithPolicy(ctx, body, settings.strictMode, !policy.OAuth)
		if len(settings.sensitiveWords) > 0 {
			body = helps.ObfuscateSensitiveWords(body, helps.BuildSensitiveWordMatcher(settings.sensitiveWords))
		}
	}

	preserveNativePrefix := nativeAnthropic && !cloaked && helps.ClaudeModelChecksThinkingPrefix(req, gjson.GetBytes(body, "model").String())
	if !callerCache && !nativeWire && !preserveNativePrefix {
		body = enforceCacheControlLimit(body, 4)
		body = normalizeCacheControlTTL(body)
	}

	// Extract betas from body and convert to header (for count_tokens too)
	var extraBetas []string
	extraBetas, body = extractAndRemoveBetas(body)
	// Claude Code 2.1.220's beta.messages.countTokens() always appends this beta.
	extraBetas = append(extraBetas, claudeTokenCountingBeta)
	if fp.MCPAlias && cloaked {
		mcpAliases := resolveClaudeMCPAliasOptions(ctx)
		body, _ = prepareClaudeOAuthToolNamesForUpstream(body, mcpAliases)
	}
	if !nativeWire {
		body = helps.NormalizeClaudeAdvisorToolModels(body)
		// Messages preserves empty signed thinking blocks on native requests.
		// Count the same history on caller-managed pools, including older models.
		body = sanitizeClaudeMessagesForClaudeUpstreamWithDebug(ctx, body, baseModel, callerCache || preserveNativePrefix || helps.APIKeyModelIsCompat(req))
	}
	// Two different reasons converge on the same deletions, and they must stay
	// separable.
	//
	// api.anthropic.com rejects these fields on count_tokens outright ("metadata:
	// Extra inputs are not permitted"), so they have to go for every credential
	// that lands there, opted in or not. That is upstream compatibility, not
	// fingerprinting.
	//
	// On compatible Anthropic Messages gateways the caller owns its
	// body by default: a caller that deliberately sends context_management expects
	// the token count to reflect it, so CPA must not silently rewrite the request.
	// Only an explicit claude-code-cli profile aligns the shape, and then it aligns
	// to the measured one: Claude Code 2.1.220 count_tokens carries exactly model,
	// messages and tools, never a system block.
	alignCLICountTokensShape := fp.ProfileClaudeCodeCLI
	if !nativeWire && (directAnthropic || alignCLICountTokensShape) {
		body, _ = sjson.DeleteBytes(body, "metadata")
		body, _ = sjson.DeleteBytes(body, "context_management")
		body, _ = sjson.DeleteBytes(body, "diagnostics")
	}
	if alignCLICountTokensShape && !nativeWire {
		body = util.StripClaudeCodeAttributionSystem(body)
	}
	// Runs on the finished body: payload rules can rewrite model and messages
	// long after translation, so an earlier check would not describe the request
	// that is about to be sent.
	if errMidSystem := validateClaudeMidSystemMessageModel(body, directAnthropic); errMidSystem != nil {
		return cliproxyexecutor.Response{}, errMidSystem
	}
	if directAnthropic {
		if errThinking := helps.ValidateFinalClaudeThinking(controls.forLocalValidation(body), req); errThinking != nil {
			return cliproxyexecutor.Response{}, errThinking
		}
	}
	body = controls.restoreForUpstream(body)
	if callerCache {
		var errCache error
		body, errCache = limitClaudeCallerCache(originalPayload, body)
		if errCache != nil {
			return cliproxyexecutor.Response{}, errCache
		}
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, nativePrompt, body); errPrompt != nil {
		return cliproxyexecutor.Response{}, errPrompt
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	if errHeaders := applyClaudeHeadersWithNativeProfile(httpReq, auth, apiKey, false, extraBetas, body, e.cfg, incomingHeaders, nativePassthrough, false, usesNativeContract, claudeSessionID); errHeaders != nil {
		return cliproxyexecutor.Response{}, errHeaders
	}
	if nativeWire {
		preserveNativeClaudeMessageBetas(httpReq.Header, incomingHeaders, extraBetas)
	}
	if fp.ProfileClaudeCodeCLI || cloaked || nativePassthrough {
		helps.ApplyClaudeCodeRequestMetadata(httpReq, body, incomingHeaders, confirmedClaudeCode, nil)
	}
	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      body,
		Provider:  e.upstreamRequestLogProvider(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	resp, err := doClaudeUpstreamRequest(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, err
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, resp.StatusCode, resp.Header.Clone())
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if errLimit := validateClaudeResponseContentLength(resp, claudeMaxErrorResponseBytes, "token-count error"); errLimit != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errLimit)
			if errClose := resp.Body.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
			return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(errLimit, resp.Header)
		}
		// Decompress error responses — pass the Content-Encoding value (may be empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.  This keeps error-path behaviour consistent with the success path.
		errBody, decErr := decodeResponseBodyWithMemoryLimit(resp.Body, claudeResponseContentEncoding(resp.Header), claudeMaxDecoderMemory)
		if decErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, decErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(decErr, &tooLarge) {
				return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(decErr, resp.Header)
			}
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			return cliproxyexecutor.Response{}, classifyClaudeUpstreamError(resp.StatusCode, resp.Header, []byte(msg))
		}
		b, readErr := readClaudeResponseBodyLimited(errBody, claudeMaxErrorResponseBytes, "token-count error")
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(readErr, &tooLarge) {
				if errClose := errBody.Close(); errClose != nil {
					log.Errorf("response body close error: %v", errClose)
				}
				return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(readErr, resp.Header)
			}
			msg := fmt.Sprintf("failed to read error response body: %v", readErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			b = []byte(msg)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		if nativeWire {
			if rejection := claudeMessagesValidationRejection(httpReq, resp, b, nativeWire); rejection != nil {
				return cliproxyexecutor.Response{}, rejection
			}
		}
		return cliproxyexecutor.Response{}, classifyClaudeUpstreamError(resp.StatusCode, resp.Header, b)
	}
	if errLimit := validateClaudeResponseContentLength(resp, claudeMaxTokenCountResponseBytes, "token-count"); errLimit != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errLimit)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(errLimit, resp.Header)
	}
	decodedBody, err := decodeResponseBodyWithMemoryLimit(resp.Body, claudeResponseContentEncoding(resp.Header), claudeMaxDecoderMemory)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(err, resp.Header)
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := readClaudeResponseBodyLimited(decodedBody, claudeMaxTokenCountResponseBytes, "token-count")
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return cliproxyexecutor.Response{}, withClaudeUpstreamResponseMetadata(err, resp.Header)
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	count := gjson.GetBytes(data, "input_tokens").Int()
	out := sdktranslator.TranslateTokenCount(ctx, to, responseFormat, count, data)
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Header.Clone()}, nil
}
