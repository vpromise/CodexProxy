package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (e *ClaudeExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if opts.Alt == "responses/compact" {
		return resp, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := fmt.Sprintf("%s/v1/messages?beta=true", baseURL)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)
	// Real Claude OAuth always signs CCH. An opted-in API key signs only where
	// native does, so a third-party gateway keeps a cache-stable billing header.
	// Default API-key and delegated-provider requests preserve the caller body.
	cchSigning := claudeCCHSigningEnabled(apiKey, fp.ProfileClaudeCodeCLI, url)

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	defer reporter.TrackFailure(ctx, &err)
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	to := sdktranslator.FromString("claude")
	var replayScope claudeThinkingReplayScope
	if claudeThinkingReplayEnabled(auth, req, opts) {
		req, replayScope = prepareClaudeThinkingReplayRequest(ctx, auth, req, opts)
	}
	defer func() {
		if err != nil && replayScope.replayApplied && shouldClearClaudeThinkingReplayAfterError(err) {
			clearClaudeThinkingReplayContent(ctx, replayScope)
		}
	}()
	// Use an upstream stream whenever the downstream response needs translation
	// from Claude events. Native Claude responses use the JSON response path.
	upstreamStream := responseFormat != to
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	incomingHeaders, claudeCodeDetection := detectIncomingClaudeCodeRequest(ctx, opts.Headers, originalPayload, false, e.cfg)
	nativeAnthropic := from == to && isAnthropicUpstreamBase(baseURL)
	if from == to && auth != nil {
		req = helps.BindClaudeCatalogModel(req, auth, baseModel)
	}
	customNative := e.customNativeMessages(ctx, auth, req, from, baseURL)
	controls := e.callerClaudeMessageControls(ctx, auth, req, opts, originalPayload, nativeAnthropic, customNative)
	strictMessages, nativeWire, callerCache := controls.strict, controls.nativeWire, controls.callerCache
	singleUserTurn := strictMessages && callerClaudeSingleUserTurn(originalPayload)
	callerSkippedCache := strictMessages && countCacheControls(originalPayload) == 0
	blockCacheSingleTurn := singleUserTurn && !callerSkippedCache && !gjson.GetBytes(originalPayload, "cache_control").Exists()
	confirmedClaudeCode := claudeCodeDetection.Confirmed
	if nativeAnthropic && !confirmedClaudeCode {
		if errBeta := validateClaudeMessagesBetas(originalPayload, incomingHeaders); errBeta != nil {
			return resp, errBeta
		}
	}
	claudeSessionID := ""
	if fp.ProfileClaudeCodeCLI {
		claudeSessionID = helps.ClaudeAgentSessionUUIDForRequest(incomingHeaders, originalPayload, req.Payload, confirmedClaudeCode, opts.Metadata, req.Metadata)
	}

	continuityCtx := &helps.ClaudeContinuityContext{}
	ctx = helps.WithClaudeContinuityContext(ctx, continuityCtx)
	ctx = helps.WithIncomingHeaders(ctx, incomingHeaders)
	ctx = helps.WithClaudeExecutionMetadata(ctx, helps.ClaudeRequestHasExecutionMetadata(opts.Metadata, req.Metadata))
	if claudeSessionID != "" {
		ctx = helps.WithClaudeSessionID(ctx, claudeSessionID)
	}

	isCompat := helps.APIKeyModelIsCompat(req)
	wirePolicy, wireSettings := resolveClaudeWirePolicy(e.cfg, auth, apiKey, confirmedClaudeCode)
	ctx = e.pinChatSystemPlacement(ctx, auth, from, upstreamModel, wirePolicy, wireSettings)
	originalTranslated, body, errTranslate := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, upstreamStream, isCompat, e.toolSchemaNormalizationTarget(nativeWire || callerCache))
	if errTranslate != nil {
		return resp, errTranslate
	}
	body = helps.SetStringIfDifferent(body, "model", upstreamModel)
	if isAnthropicUpstreamBase(baseURL) {
		if errThread := helps.ValidateClaudeThreadRequest(body, false); errThread != nil {
			return resp, errThread
		}
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, originalPayload, body); errPrompt != nil {
		return resp, errPrompt
	}
	nativeThinkingWire := bytes.Clone(body)

	// Native Messages callers own their thinking controls. An explicit model
	// suffix still requests canonical rendering.
	if controls.shouldApplyThinking() {
		body, err = applyClaudeRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier(), nativeAnthropic)
		if err != nil {
			return resp, err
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

	// Apply cloaking (system prompt injection, fake user ID, sensitive word obfuscation)
	// based on client type and configuration.
	bodyBeforeCloaking := body
	isProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(bodyBeforeCloaking)
	var cloaked bool
	var dateGeneratedAt time.Time
	if !nativeWire {
		body, cloaked, err = applyCloakingInternal(
			ctx,
			e.cfg,
			auth,
			body,
			apiKey,
			confirmedClaudeCode,
			cchSigning,
			false,
			nativeAnthropic && (blockCacheSingleTurn || helps.ClaudeModelChecksThinkingPrefix(req, upstreamModel)),
			callerCache,
			&dateGeneratedAt,
		)
		if err != nil {
			return resp, err
		}
	}
	nativePassthrough := confirmedClaudeCode && !cloaked
	nativeHelperProfile := claudeCodeDetection.HelperProfile && nativePassthrough
	body = restoreClaudeHelperOutputConfigIfEligible(nativeThinkingWire, body, req, opts, from.String(), to.String(), claudeCodeDetection, nativePassthrough)
	systemPlacementState := captureClaudeCodeSystemPlacement(bodyBeforeCloaking, body, cloaked)
	fableState := captureClaudeCodeFableState(bodyBeforeCloaking, body, cloaked)
	// Only the Messages endpoint on Anthropic itself was captured; count_tokens
	// keeps its own shape and other gateways never see this field.
	diagnosticsState := claudeDiagnosticsRequestState{}
	if !isProbeOrHelper {
		isProbeOrHelper = helps.IsClaudeProbeOrHelperRequest(body)
	}
	if continuityCtx.Initialized {
		diagnosticsState = claudeDiagnosticsRequestState{
			key:      continuityCtx.Key,
			sequence: continuityCtx.Sequence,
			promptID: continuityCtx.PromptID,
		}
	}
	contextManagementState := claudeCodeContextManagementState{
		eligible:    cloaked && isAnthropicUpstreamBase(baseURL),
		callerOwned: gjson.GetBytes(body, "context_management").Exists(),
	}
	diagnosticsBeforeInjection := gjson.GetBytes(body, "diagnostics")
	diagnosticsInjectedByCPA := false
	if contextManagementState.eligible {
		body, contextManagementState.automaticallyInjected = injectClaudeCodeContextManagement(body)
		if fp.InjectDiagnostics && !isProbeOrHelper {
			diagnosticsInjectedByCPA = true
			if continuityCtx.Initialized {
				body, diagnosticsState = injectClaudeDiagnosticsWithState(body, continuityCtx.Key, continuityCtx.Sequence, continuityCtx.PreviousMessageID, continuityCtx.PromptID)
			} else {
				body, diagnosticsState = injectClaudeDiagnostics(ctx, body, auth, claudeSessionID)
			}
		}
	}

	if !nativeWire {
		body = helps.NormalizeClaudeAdvisorToolModels(body)
	}
	requestedModel := helps.PayloadRequestedModel(opts, req.Model)
	requestPath := helps.PayloadRequestPath(opts)
	var touchedPayloadPaths map[string]bool
	body, touchedPayloadPaths = helps.ApplyPayloadConfigWithTrackedPaths(
		e.cfg,
		baseModel,
		to.String(),
		from.String(),
		"",
		body,
		originalTranslated,
		requestedModel,
		requestPath,
		opts.Headers,
		claudeMessagesTrackedPayloadPaths...,
	)
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, nativePrompt, body); errPrompt != nil {
		return resp, errPrompt
	}
	contextManagementState.payloadRuleTouched = touchedPayloadPaths["context_management"]
	body = reconcileClaudeCodeSystemPlacementAfterPayload(body, systemPlacementState)
	wasProbeOrHelper := isProbeOrHelper
	isProbeOrHelper = helps.IsClaudeProbeOrHelperRequest(body)
	if isProbeOrHelper {
		diagnosticsState = claudeDiagnosticsRequestState{}
		if diagnosticsInjectedByCPA && !touchedPayloadPaths["diagnostics"] {
			if diagnosticsBeforeInjection.Exists() {
				body, _ = sjson.SetRawBytes(body, "diagnostics", []byte(diagnosticsBeforeInjection.Raw))
			} else {
				body, _ = sjson.DeleteBytes(body, "diagnostics")
			}
		}
		if cloaked {
			body = helps.StripClaudeBillingTags(body)
		}
		if continuityCtx != nil {
			*continuityCtx = helps.ClaudeContinuityContext{}
		}
	} else if wasProbeOrHelper {
		// Declassified as probe (e.g. payload override changed max_tokens: 1 to normal request):
		// Initialize continuity and diagnostics if cloaked and eligible.
		if cloaked {
			existingPrevReq, existingPromptID := helps.ExtractClaudeBillingTags(body)
			prevReq, promptID, cCtx, ok := resolveClaudeContinuityTags(ctx, auth, incomingHeaders, body, confirmedClaudeCode, existingPrevReq, existingPromptID)
			if ok {
				if continuityCtx != nil {
					*continuityCtx = cCtx
				}
				diagnosticsState = claudeDiagnosticsRequestState{key: cCtx.Key, sequence: cCtx.Sequence, promptID: promptID}
				body = helps.InjectClaudeBillingTags(body, prevReq, promptID)
				if fp.InjectDiagnostics && isAnthropicUpstreamBase(baseURL) && !touchedPayloadPaths["diagnostics"] {
					body, diagnosticsState = injectClaudeDiagnosticsWithState(body, cCtx.Key, cCtx.Sequence, cCtx.PreviousMessageID, promptID)
				}
			}
		}
	}
	body = reconcileClaudeCodeFableModelAfterPayload(
		body,
		fableState,
		touchedPayloadPaths["fallbacks"],
		touchedPayloadPaths["thinking.display"],
		cloaked,
		isProbeOrHelper,
	)
	if customNative {
		if err = helps.ValidateCustomNativeClaudeMessages(originalPayload, body, incomingHeaders, auth.Attributes); err != nil {
			return resp, err
		}
	} else if !nativeWire {
		body = ensureModelMaxTokens(body, baseModel)
	}

	finalModel := gjson.GetBytes(body, "model").String()
	usesNativeContract := nativeAnthropic && (nativeWire || helps.ClaudeModelUsesNativeContract(req, finalModel))
	if usesNativeContract {
		validation := claudeNativeValidationOptions(auth, incomingHeaders)
		validation.Stream = upstreamStream
		if err := controls.validateNativeClaudeMessages(originalPayload, body, req, finalModel, validation, touchedPayloadPaths); err != nil {
			return resp, err
		}
	}
	body = controls.applyForcedToolPolicy(body, usesNativeContract, cloaked)
	body = reconcileClaudeCodeContextManagement(body, contextManagementState)
	if !customNative && (!usesNativeContract || cloaked) {
		body = normalizeClaudeSamplingForUpstream(body, nativePassthrough)
	}

	// Anthropic validates the whole caller prefix on these models. Preserve
	// native history and cache policy independently of client fingerprinting.
	preserveNativePrefix := nativeAnthropic && !cloaked && helps.ClaudeModelChecksThinkingPrefix(req, finalModel)
	callerOwnedCache := blockCacheSingleTurn && !cloaked
	// An unmarked native tool continuation has the same cache opt-in contract as its first turn.
	preserveUncached := callerSkippedCache && (singleUserTurn || !cloaked)
	if !callerCache && !nativeWire && !preserveUncached && !preserveNativePrefix && !callerOwnedCache {
		ownsCacheControl := shouldEnsureCacheControl(body, cloaked, nativePassthrough)
		body = prepareClaudeCacheControlForUpstream(body, nativeThinkingWire, incomingHeaders, ownsCacheControl, fp.ProfileClaudeCodeCLI, isProbeOrHelper)
	}
	// Payload rules and other request processing may rewrite stream. Keep the
	// upstream body, transport headers, and response parser on one authority.
	// An omitted stream flag already means a non-streaming Messages request.
	streamField := gjson.GetBytes(body, "stream")
	if streamField.Exists() || upstreamStream || (!nativeWire && !nativeHelperProfile) {
		body = helps.SetBoolIfDifferent(body, "stream", upstreamStream)
	}

	// Extract betas from body and convert to header
	var extraBetas []string
	extraBetas, body = extractAndRemoveBetas(body)
	bodyForTranslation := body
	bodyForUpstream := body
	threadScope := e.claudeThreadScope(ctx, auth, req, opts, baseURL) + fmt.Sprintf("|aliases=%t", fp.MCPAlias && cloaked)
	var oauthToolNamesReverseMap map[string]string
	if fp.MCPAlias && cloaked {
		if helps.ClaudeThreadContinues(bodyForUpstream) {
			_, aliasStore := e.threadStores()
			var found bool
			oauthToolNamesReverseMap, found = aliasStore.Load(threadScope, gjson.GetBytes(bodyForUpstream, "thread.previous_message_id").String())
			if !found {
				return resp, helps.ClaudeThreadNotFoundError{}
			}
		} else {
			mcpAliases := resolveClaudeMCPAliasOptions(ctx)
			bodyForUpstream, oauthToolNamesReverseMap = prepareClaudeOAuthToolNamesForUpstream(bodyForUpstream, mcpAliases)
		}
	}
	if !nativeWire {
		bodyForUpstream = sanitizeClaudeMessagesForClaudeUpstreamWithDebug(ctx, bodyForUpstream, baseModel, strictMessages || preserveNativePrefix || helps.APIKeyModelIsCompat(req))
	}
	if !nativeWire && fp.ApplyCLIIdentity {
		bodyForUpstream, err = applyClaudeCLIIdentity(bodyForUpstream, auth, apiKey, claudeSessionID, fp.SynthesizeIdentity)
		if err != nil {
			return resp, err
		}
	}
	if cloaked && len(wireSettings.sensitiveWords) > 0 {
		matcher := helps.BuildSensitiveWordMatcher(wireSettings.sensitiveWords)
		bodyForUpstream = helps.ObfuscateSensitiveWords(bodyForUpstream, matcher)
	}
	if isAnthropicUpstreamBase(baseURL) {
		if errThread := helps.ValidateClaudeThreadRequest(bodyForUpstream, false); errThread != nil {
			return resp, errThread
		}
	}
	bodyForUpstream, responsesReplay, errReplay := e.prepareResponsesReplay(ctx, auth, req, opts, baseURL, bodyForUpstream, dateGeneratedAt)
	if errReplay != nil {
		return resp, errReplay
	}
	bodyForUpstream = controls.restoreForUpstream(bodyForUpstream)
	if callerCache {
		bodyForUpstream, err = limitClaudeCallerCache(originalPayload, bodyForUpstream)
		if err != nil {
			return resp, err
		}
	} else if preserveUncached && !nativeWire {
		bodyForUpstream = stripClaudeCacheControls(bodyForUpstream)
	}
	cchBilling := ""
	if !nativeWire && cchSigning && !helps.ClaudeThreadContinues(bodyForUpstream) {
		if !nativeHelperProfile || claudeBodyNeedsBillingFallback(bodyForUpstream) {
			cchBilling = claudeCCHFallbackBillingHeader(ctx, e.cfg, bodyForUpstream, claudeCodeDetection.Entrypoint)
		}
		bodyForUpstream, err = finalizeAnthropicMessagesBodyCCH(bodyForUpstream, cchBilling)
		if err != nil {
			return resp, fmt.Errorf("finalize Claude CCH: %w", err)
		}
	}
	// Runs on the finished body: payload rules can rewrite model and messages
	// long after translation, so an earlier check would not describe the request
	// that is about to be sent.
	if errMidSystem := validateClaudeMidSystemMessageModel(bodyForUpstream, isAnthropicUpstreamBase(baseURL)); errMidSystem != nil {
		return resp, errMidSystem
	}
	if isAnthropicUpstreamBase(baseURL) {
		if errThinking := helps.ValidateFinalClaudeThinking(controls.forLocalValidation(bodyForUpstream), req); errThinking != nil {
			return resp, errThinking
		}
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, nativePrompt, bodyForUpstream); errPrompt != nil {
		return resp, errPrompt
	}
	reporter.SetTranslatedReasoningEffort(bodyForUpstream, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyForUpstream))
	if err != nil {
		return resp, err
	}
	if errHeaders := applyClaudeHeadersWithNativeProfile(
		httpReq,
		auth,
		apiKey,
		upstreamStream,
		extraBetas,
		bodyForUpstream,
		e.cfg,
		incomingHeaders,
		nativePassthrough,
		nativeHelperProfile,
		usesNativeContract,
		claudeSessionID,
	); errHeaders != nil {
		return resp, errHeaders
	}
	// Caller-owned API-key and delegated profiles retain their own attribution.
	if !nativeWire && (fp.ProfileClaudeCodeCLI || cloaked) {
		refreshBilling := cloaked || claudeBillingFingerprintMessageText(nativeThinkingWire) != claudeBillingFingerprintMessageText(bodyForUpstream)
		bodyForUpstream, err = finalizeClaudeRequestFingerprint(httpReq, bodyForUpstream, cchSigning, refreshBilling)
		if err != nil {
			return resp, err
		}
	}
	if fp.ProfileClaudeCodeCLI || cloaked || nativePassthrough {
		helps.ApplyClaudeCodeRequestMetadata(httpReq, bodyForUpstream, incomingHeaders, confirmedClaudeCode, oauthToolNamesReverseMap)
	}
	threadState, errThread := e.prepareClaudeThreadBetas(ctx, httpReq, auth, req, opts, bodyForUpstream, extraBetas, incomingHeaders, touchedPayloadPaths, threadScope, cloaked, oauthToolNamesReverseMap)
	if errThread != nil {
		return resp, errThread
	}
	if strictMessages {
		preserveNativeClaudeMessageBetas(httpReq.Header, incomingHeaders, extraBetas)
	}
	fastRequest := isAnthropicUpstreamBase(baseURL) && claudeRequestIsFast(httpReq, bodyForUpstream)
	authID, authLabel, authType, authValue := claudeAuthLogIdentity(auth)
	helps.RecordAPIRequest(ctx, e.cfg, helps.UpstreamRequestLog{
		URL:       url,
		Method:    http.MethodPost,
		Headers:   httpReq.Header.Clone(),
		Body:      responsesReplay.RequestLogBody(bodyForUpstream),
		Provider:  e.upstreamRequestLogProvider(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	})

	httpClient := helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	httpClient = reporter.TrackHTTPClient(httpClient)
	httpResp, err := doClaudeUpstreamRequest(httpClient, httpReq)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, wrapClaudeFastRequestError(fastRequest, 0, err)
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		defer recordClaudeAccessTokenRejection(auth, httpResp, &err)
		if errLimit := validateClaudeResponseContentLength(httpResp, claudeMaxErrorResponseBytes, "error"); errLimit != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errLimit)
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
			return resp, withClaudeUpstreamResponseMetadata(errLimit, httpResp.Header)
		}
		// Decompress error responses — pass the Content-Encoding value (may be empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.  This keeps error-path behaviour consistent with the success path.
		errBody, decErr := decodeResponseBodyWithMemoryLimit(httpResp.Body, claudeResponseContentEncoding(httpResp.Header), claudeMaxDecoderMemory)
		if decErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, decErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(decErr, &tooLarge) {
				return resp, withClaudeUpstreamResponseMetadata(decErr, httpResp.Header)
			}
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			errClassified := classifyClaudeUpstreamError(httpResp.StatusCode, httpResp.Header, []byte(msg))
			if fastRequest {
				return resp, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, errClassified)
			}
			return resp, errClassified
		}
		b, readErr := readClaudeResponseBodyLimited(errBody, claudeMaxErrorResponseBytes, "error")
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(readErr, &tooLarge) {
				if errClose := errBody.Close(); errClose != nil {
					log.Errorf("response body close error: %v", errClose)
				}
				return resp, withClaudeUpstreamResponseMetadata(readErr, httpResp.Header)
			}
			msg := fmt.Sprintf("failed to read error response body: %v", readErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			b = []byte(msg)
		}
		helps.AppendAPIResponseChunk(ctx, e.cfg, b)
		helps.LogWithRequestID(ctx).Debugf("request error, error status: %d, error message: %s", httpResp.StatusCode, helps.SummarizeErrorBody(httpResp.Header.Get("Content-Type"), b))
		if errClose := errBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		if strictMessages || customNative {
			if rejection := claudeMessagesValidationRejection(httpReq, httpResp, b, nativeWire && !fastRequest); rejection != nil {
				return resp, rejection
			}
		}
		if fastRequest {
			return resp, newClaudeFastDirectResponseError(httpResp, b)
		}
		return resp, classifyClaudeUpstreamError(httpResp.StatusCode, httpResp.Header, b)
	}
	if errLimit := validateClaudeResponseContentLength(httpResp, claudeMaxNonStreamResponseBytes, "non-stream"); errLimit != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, errLimit)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return resp, withClaudeUpstreamResponseMetadata(errLimit, httpResp.Header)
	}
	decodedBody, err := decodeResponseBodyWithMemoryLimit(httpResp.Body, claudeResponseContentEncoding(httpResp.Header), claudeMaxDecoderMemory)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		var tooLarge claudeResponseTooLargeError
		if errors.As(err, &tooLarge) {
			return resp, withClaudeUpstreamResponseMetadata(err, httpResp.Header)
		}
		return resp, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(err, httpResp.Header))
	}
	defer func() {
		if errClose := decodedBody.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
	}()
	data, err := readClaudeResponseBodyLimited(decodedBody, claudeMaxNonStreamResponseBytes, "non-stream")
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		return resp, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(err, httpResp.Header))
	}
	helps.AppendAPIResponseChunk(ctx, e.cfg, data)
	if upstreamStream {
		var streamUsage helps.StreamUsageBuffer
		lines := bytes.Split(data, []byte("\n"))
		for _, line := range lines {
			streamUsage.ObserveClaudeStream(line)
		}
		if errValidate := validateClaudeStreamingResponse(data); errValidate != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errValidate)
			errValidate = wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(errValidate, httpResp.Header))
			streamUsage.PublishFailure(ctx, reporter, errValidate)
			return resp, errValidate
		}
		if threadState != nil {
			if _, errState := io.Copy(io.Discard, threadState.StreamReader(bytes.NewReader(data), nil)); errState != nil {
				return resp, errState
			}
		}
		if responsesReplay != nil {
			collectCompletedClaudeResponsesReplay(ctx, responsesReplay, lines)
		}
		commitClaudeContinuity(diagnosticsState, claudeMessageIDFromSSE(data), helps.HeaderValueCaseInsensitive(httpResp.Header, "request-id"))
		for i, line := range lines {
			restoredLine, errRestore := restoreClaudeOAuthToolNamesFromStreamLine(line, oauthToolNamesReverseMap)
			if errRestore != nil {
				errRestore = fmt.Errorf("restore Claude OAuth tool name from streaming response: %w", errRestore)
				helps.RecordAPIResponseError(ctx, e.cfg, errRestore)
				errRestore = wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(errRestore, httpResp.Header))
				streamUsage.PublishFailure(ctx, reporter, errRestore)
				return resp, errRestore
			}
			lines[i] = restoredLine
		}
		streamUsage.Publish(ctx, reporter)
		data = bytes.Join(lines, []byte("\n"))
	} else {
		threadState.Commit(helps.ClaudeThreadResponseID(data))
		commitClaudeContinuity(diagnosticsState, claudeMessageIDFromResponse(data), helps.HeaderValueCaseInsensitive(httpResp.Header, "request-id"))
		reporter.Publish(ctx, helps.ParseClaudeUsage(data))
		var errRestore error
		data, errRestore = restoreClaudeOAuthToolNamesFromResponse(data, oauthToolNamesReverseMap)
		if errRestore != nil {
			errRestore = fmt.Errorf("restore Claude OAuth tool name from response: %w", errRestore)
			helps.RecordAPIResponseError(ctx, e.cfg, errRestore)
			return resp, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(errRestore, httpResp.Header))
		}
	}
	data = e.restoreResponseModel(data, req.Model)
	cacheClaudeThinkingReplayResponse(ctx, replayScope, data)
	var param any
	out := sdktranslator.TranslateNonStream(
		responsesReplay.ResponseContext(ctx),
		to,
		responseFormat,
		req.Model,
		opts.OriginalRequest,
		bodyForTranslation,
		data,
		&param,
	)
	if responseFormat == sdktranslator.FormatOpenAIResponse {
		out = helps.EnsureResponsesUsageDetails(out)
	}
	resp = cliproxyexecutor.Response{Payload: out, Headers: httpResp.Header.Clone()}
	return resp, nil
}
