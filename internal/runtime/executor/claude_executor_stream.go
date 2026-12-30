package executor

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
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

func (e *ClaudeExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (_ *cliproxyexecutor.StreamResult, err error) {
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusNotImplemented, msg: "/responses/compact not supported"}
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	upstreamModel := e.upstreamModel(baseModel)

	apiKey, baseURL := claudeCreds(auth)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	url := fmt.Sprintf("%s/v1/messages?beta=true", baseURL)
	fp := resolveClaudeFingerprintPolicy(e.cfg, auth, apiKey)
	defer func() {
		if cancelErr := newClaudeOAuthCancellationError(ctx, fp.OAuthCancellation, err); cancelErr != nil {
			err = cancelErr
		}
	}()
	// Same split as Execute: OAuth signs everywhere, an opted-in API key only on
	// upstreams the native gate accepts.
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
			return nil, errBeta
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
	originalTranslated, body, errTranslate := helps.TranslateRequestPairWithAPIKeyModelCompatibilityChecked(ctx, opts.Headers, e.cfg, from, to, baseModel, originalPayload, req.Payload, true, isCompat, e.toolSchemaNormalizationTarget(nativeWire || callerCache))
	if errTranslate != nil {
		return nil, errTranslate
	}
	body = helps.SetStringIfDifferent(body, "model", upstreamModel)
	if isAnthropicUpstreamBase(baseURL) {
		if errThread := helps.ValidateClaudeThreadRequest(body, false); errThread != nil {
			return nil, errThread
		}
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, originalPayload, body); errPrompt != nil {
		return nil, errPrompt
	}
	nativeThinkingWire := bytes.Clone(body)

	// Native Messages callers own their thinking controls. An explicit model
	// suffix still requests canonical rendering.
	if controls.shouldApplyThinking() {
		body, err = applyClaudeRequestThinking(body, req, opts, from.String(), to.String(), e.Identifier(), nativeAnthropic)
		if err != nil {
			return nil, err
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
			return nil, err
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
		return nil, errPrompt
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
			return nil, err
		}
	} else if !nativeWire {
		body = ensureModelMaxTokens(body, baseModel)
	}

	finalModel := gjson.GetBytes(body, "model").String()
	usesNativeContract := nativeAnthropic && (nativeWire || helps.ClaudeModelUsesNativeContract(req, finalModel))
	if usesNativeContract {
		validation := claudeNativeValidationOptions(auth, incomingHeaders)
		validation.Stream = true
		if err := controls.validateNativeClaudeMessages(originalPayload, body, req, finalModel, validation, touchedPayloadPaths); err != nil {
			return nil, err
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

	// ExecuteStream consumes SSE even when the SDK caller omitted the wire
	// flag or a payload rule changed it.
	body = helps.SetBoolIfDifferent(body, "stream", true)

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
				return nil, helps.ClaudeThreadNotFoundError{}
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
			return nil, err
		}
	}
	if cloaked && len(wireSettings.sensitiveWords) > 0 {
		matcher := helps.BuildSensitiveWordMatcher(wireSettings.sensitiveWords)
		bodyForUpstream = helps.ObfuscateSensitiveWords(bodyForUpstream, matcher)
	}
	if isAnthropicUpstreamBase(baseURL) {
		if errThread := helps.ValidateClaudeThreadRequest(bodyForUpstream, false); errThread != nil {
			return nil, errThread
		}
	}
	bodyForUpstream, responsesReplay, errReplay := e.prepareResponsesReplay(ctx, auth, req, opts, baseURL, bodyForUpstream, dateGeneratedAt)
	if errReplay != nil {
		return nil, errReplay
	}
	bodyForUpstream = controls.restoreForUpstream(bodyForUpstream)
	if callerCache {
		bodyForUpstream, err = limitClaudeCallerCache(originalPayload, bodyForUpstream)
		if err != nil {
			return nil, err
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
			return nil, fmt.Errorf("finalize Claude CCH: %w", err)
		}
	}
	// Runs on the finished body: payload rules can rewrite model and messages
	// long after translation, so an earlier check would not describe the request
	// that is about to be sent.
	if errMidSystem := validateClaudeMidSystemMessageModel(bodyForUpstream, isAnthropicUpstreamBase(baseURL)); errMidSystem != nil {
		return nil, errMidSystem
	}
	if isAnthropicUpstreamBase(baseURL) {
		if errThinking := helps.ValidateFinalClaudeThinking(controls.forLocalValidation(bodyForUpstream), req); errThinking != nil {
			return nil, errThinking
		}
	}
	if errPrompt := helps.ValidateNativeClaudePrompt(nativeWire, nativePrompt, bodyForUpstream); errPrompt != nil {
		return nil, errPrompt
	}
	reporter.SetTranslatedReasoningEffort(bodyForUpstream, to.String())
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyForUpstream))
	if err != nil {
		return nil, err
	}
	if errHeaders := applyClaudeHeadersWithNativeProfile(
		httpReq,
		auth,
		apiKey,
		true,
		extraBetas,
		bodyForUpstream,
		e.cfg,
		incomingHeaders,
		nativePassthrough,
		nativeHelperProfile,
		usesNativeContract,
		claudeSessionID,
	); errHeaders != nil {
		return nil, errHeaders
	}
	// Caller-owned API-key and delegated profiles retain their own attribution.
	if !nativeWire && (fp.ProfileClaudeCodeCLI || cloaked) {
		refreshBilling := cloaked || claudeBillingFingerprintMessageText(nativeThinkingWire) != claudeBillingFingerprintMessageText(bodyForUpstream)
		bodyForUpstream, err = finalizeClaudeRequestFingerprint(httpReq, bodyForUpstream, cchSigning, refreshBilling)
		if err != nil {
			return nil, err
		}
	}
	if fp.ProfileClaudeCodeCLI || cloaked || nativePassthrough {
		helps.ApplyClaudeCodeRequestMetadata(httpReq, bodyForUpstream, incomingHeaders, confirmedClaudeCode, oauthToolNamesReverseMap)
	}
	threadState, errThread := e.prepareClaudeThreadBetas(ctx, httpReq, auth, req, opts, bodyForUpstream, extraBetas, incomingHeaders, touchedPayloadPaths, threadScope, cloaked, oauthToolNamesReverseMap)
	if errThread != nil {
		return nil, errThread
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
		return nil, wrapClaudeFastRequestError(fastRequest, 0, err)
	}
	helps.RecordAPIResponseMetadata(ctx, e.cfg, httpResp.StatusCode, httpResp.Header.Clone())
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		defer recordClaudeAccessTokenRejection(auth, httpResp, &err)
		if errLimit := validateClaudeResponseContentLength(httpResp, claudeMaxErrorResponseBytes, "stream error"); errLimit != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, errLimit)
			if errClose := httpResp.Body.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
			return nil, withClaudeUpstreamResponseMetadata(errLimit, httpResp.Header)
		}
		// Decompress error responses — pass the Content-Encoding value (may be empty)
		// and let decodeResponseBody handle both header-declared and magic-byte-detected
		// compression.  This keeps error-path behaviour consistent with the success path.
		errBody, decErr := decodeResponseBodyWithMemoryLimit(httpResp.Body, claudeResponseContentEncoding(httpResp.Header), claudeMaxDecoderMemory)
		if decErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, decErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(decErr, &tooLarge) {
				return nil, withClaudeUpstreamResponseMetadata(decErr, httpResp.Header)
			}
			msg := fmt.Sprintf("failed to decode error response body: %v", decErr)
			helps.LogWithRequestID(ctx).Warn(msg)
			errClassified := classifyClaudeUpstreamError(httpResp.StatusCode, httpResp.Header, []byte(msg))
			if fastRequest {
				return nil, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, errClassified)
			}
			return nil, errClassified
		}
		b, readErr := readClaudeResponseBodyLimited(errBody, claudeMaxErrorResponseBytes, "stream error")
		if readErr != nil {
			helps.RecordAPIResponseError(ctx, e.cfg, readErr)
			var tooLarge claudeResponseTooLargeError
			if errors.As(readErr, &tooLarge) {
				if errClose := errBody.Close(); errClose != nil {
					log.Errorf("response body close error: %v", errClose)
				}
				return nil, withClaudeUpstreamResponseMetadata(readErr, httpResp.Header)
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
				return nil, rejection
			}
		}
		if fastRequest {
			return nil, newClaudeFastDirectResponseError(httpResp, b)
		}
		return nil, classifyClaudeUpstreamError(httpResp.StatusCode, httpResp.Header, b)
	}
	decodedBody, err := decodeResponseBodyWithMemoryLimit(httpResp.Body, claudeResponseContentEncoding(httpResp.Header), claudeMaxDecoderMemory)
	if err != nil {
		helps.RecordAPIResponseError(ctx, e.cfg, err)
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("response body close error: %v", errClose)
		}
		return nil, wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, withClaudeUpstreamResponseMetadata(err, httpResp.Header))
	}
	streamBody := threadState.StreamReader(decodedBody, func(messageID string) {
		commitClaudeContinuity(diagnosticsState, messageID, helps.HeaderValueCaseInsensitive(httpResp.Header, "request-id"))
	})
	out := make(chan cliproxyexecutor.StreamChunk, 1)
	go func() {
		defer close(out)
		defer func() {
			if errClose := decodedBody.Close(); errClose != nil {
				log.Errorf("response body close error: %v", errClose)
			}
		}()
		var streamUsage helps.StreamUsageBuffer
		defer streamUsage.Publish(ctx, reporter)
		emitCancellation := func(cause error) bool {
			cancelErr := newClaudeOAuthCancellationError(ctx, fp.OAuthCancellation, cause)
			if cancelErr == nil {
				return false
			}
			helps.RecordAPIResponseError(ctx, e.cfg, cancelErr)
			streamUsage.PublishFailure(ctx, reporter, cancelErr)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: cancelErr}:
			default:
			}
			return true
		}
		emitResponseError := func(errResponse error) {
			errResponse = wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, errResponse)
			helps.RecordAPIResponseError(ctx, e.cfg, errResponse)
			streamUsage.PublishFailure(ctx, reporter, errResponse)
			select {
			case out <- cliproxyexecutor.StreamChunk{Err: errResponse}:
			case <-ctx.Done():
			}
		}
		emitIncompleteStreamError := func() {
			emitResponseError(statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream stream closed before message_stop"})
		}

		// If the response target is Claude, directly forward complete SSE events without translation.
		if responseFormat == to {
			scanner := helps.NewCodexSSEScanner(ctx, streamBody, 52_428_800) // 50MB
			var event bytes.Buffer
			var upstreamMessageID string
			upstreamCompleted := false
			flushEvent := func() bool {
				if event.Len() == 0 {
					return true
				}
				cloned := bytes.Clone(event.Bytes())
				event.Reset()
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: cloned}:
					return true
				case <-ctx.Done():
					return false
				}
			}
			for scanner.Scan() {
				line := scanner.Bytes()
				helps.AppendAPIResponseChunk(ctx, e.cfg, line)
				if streamErr, isError := claudeStreamErrorFromLine(line, httpResp.Header); isError {
					emitResponseError(streamErr)
					return
				}
				observeClaudeStreamLine(line, &upstreamMessageID, &upstreamCompleted)
				streamUsage.ObserveClaudeStream(line)
				restoredLine, errRestore := restoreClaudeOAuthToolNamesFromStreamLine(line, oauthToolNamesReverseMap)
				if errRestore != nil {
					emitResponseError(fmt.Errorf("restore Claude OAuth tool name from streaming response: %w", errRestore))
					return
				}
				line = e.restoreResponseModel(restoredLine, req.Model)
				event.Write(line)
				event.WriteByte('\n')
				if len(bytes.TrimSpace(line)) == 0 {
					if !flushEvent() {
						emitCancellation(ctx.Err())
						return
					}
					if upstreamCompleted {
						break
					}
				}
			}
			if !flushEvent() {
				emitCancellation(ctx.Err())
				return
			}
			if !upstreamCompleted {
				if emitCancellation(scanner.Err()) {
					return
				}
				if errScan := scanner.Err(); errScan != nil {
					errScan = wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, errScan)
					helps.RecordAPIResponseError(ctx, e.cfg, errScan)
					streamUsage.PublishFailure(ctx, reporter, errScan)
					select {
					case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
					case <-ctx.Done():
					}
					return
				}
				emitIncompleteStreamError()
				return
			}
			commitClaudeContinuity(diagnosticsState, upstreamMessageID, helps.HeaderValueCaseInsensitive(httpResp.Header, "request-id"))
			return
		}

		// For other formats, use translation
		scanner := helps.NewCodexSSEScanner(ctx, streamBody, 52_428_800) // 50MB
		var param any
		var upstreamMessageID string
		var responsesCollector *claudeThinkingReplayStreamAccumulator
		translationCtx := responsesReplay.ResponseContext(ctx)
		if responsesReplay != nil {
			responsesCollector = newClaudeResponsesReplayCollector()
		}
		upstreamCompleted := false
		for scanner.Scan() {
			line := scanner.Bytes()
			helps.AppendAPIResponseChunk(ctx, e.cfg, line)
			if streamErr, isError := claudeStreamErrorFromLine(line, httpResp.Header); isError {
				emitResponseError(streamErr)
				return
			}
			observeClaudeStreamLine(line, &upstreamMessageID, &upstreamCompleted)
			streamUsage.ObserveClaudeStream(line)
			restoredLine, errRestore := restoreClaudeOAuthToolNamesFromStreamLine(line, oauthToolNamesReverseMap)
			if errRestore != nil {
				emitResponseError(fmt.Errorf("restore Claude OAuth tool name from streaming response: %w", errRestore))
				return
			}
			if responsesCollector != nil {
				responsesCollector.observe(line)
				if upstreamCompleted {
					if content, complete := responsesCollector.content(); complete {
						responsesReplay.Complete(ctx, content)
					}
				}
			}
			line = e.restoreResponseModel(restoredLine, req.Model)
			chunks := sdktranslator.TranslateStream(
				translationCtx,
				to,
				responseFormat,
				req.Model,
				opts.OriginalRequest,
				bodyForTranslation,
				bytes.Clone(line),
				&param,
			)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				for i, chunk := range chunks {
					chunks[i] = helps.EnsureResponsesUsageDetails(chunk)
				}
			}
			for i := range chunks {
				select {
				case out <- cliproxyexecutor.StreamChunk{Payload: chunks[i]}:
				case <-ctx.Done():
					emitCancellation(ctx.Err())
					return
				}
			}
			if upstreamCompleted {
				break
			}
		}
		if !upstreamCompleted {
			if emitCancellation(scanner.Err()) {
				return
			}
			if errScan := scanner.Err(); errScan != nil {
				errScan = wrapClaudeFastRequestError(fastRequest, httpResp.StatusCode, errScan)
				helps.RecordAPIResponseError(ctx, e.cfg, errScan)
				streamUsage.PublishFailure(ctx, reporter, errScan)
				select {
				case out <- cliproxyexecutor.StreamChunk{Err: errScan}:
				case <-ctx.Done():
				}
				return
			}
			emitIncompleteStreamError()
			return
		}
		commitClaudeContinuity(diagnosticsState, upstreamMessageID, helps.HeaderValueCaseInsensitive(httpResp.Header, "request-id"))
	}()
	result := &cliproxyexecutor.StreamResult{Headers: httpResp.Header.Clone(), Chunks: out}
	if replayScope.valid() {
		result = wrapClaudeThinkingReplayStream(ctx, result, replayScope)
	}
	return result, nil
}

func claudeStreamErrorFromLine(line []byte, headers http.Header) (error, bool) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return nil, false
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if !gjson.ValidBytes(payload) || !strings.EqualFold(strings.TrimSpace(gjson.GetBytes(payload, "type").String()), "error") {
		return nil, false
	}
	statusCode := 0
	for _, path := range []string{"status", "status_code", "error.status", "error.status_code"} {
		statusCode = int(gjson.GetBytes(payload, path).Int())
		if statusCode >= http.StatusBadRequest && statusCode <= 599 {
			break
		}
	}
	if statusCode < http.StatusBadRequest || statusCode > 599 {
		switch strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "error.type").String())) {
		case "invalid_request_error":
			statusCode = http.StatusBadRequest
		case "authentication_error":
			statusCode = http.StatusUnauthorized
		case "billing_error":
			statusCode = http.StatusPaymentRequired
		case "permission_error":
			statusCode = http.StatusForbidden
		case "not_found_error":
			statusCode = http.StatusNotFound
		case "request_too_large":
			statusCode = http.StatusRequestEntityTooLarge
		case "rate_limit_error":
			statusCode = http.StatusTooManyRequests
		case "overloaded_error":
			statusCode = 529
		case "api_error":
			statusCode = http.StatusInternalServerError
		default:
			statusCode = http.StatusBadGateway
		}
	}
	return classifyClaudeUpstreamError(statusCode, headers, payload), true
}

func validateClaudeStreamingResponse(data []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, 52_428_800)

	hasData := false
	hasMessageStart := false
	hasMessageDelta := false
	hasMessageStop := false

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		hasData = true
		if !gjson.ValidBytes(payload) {
			return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream returned malformed stream data"}
		}

		if streamErr, isError := claudeStreamErrorFromLine(line, nil); isError {
			return streamErr
		}

		root := gjson.ParseBytes(payload)
		switch root.Get("type").String() {
		case "message_start":
			message := root.Get("message")
			if strings.TrimSpace(message.Get("id").String()) == "" || strings.TrimSpace(message.Get("model").String()) == "" {
				return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream stream message_start is missing id or model"}
			}
			hasMessageStart = true
		case "message_delta":
			hasMessageDelta = true
		case "message_stop":
			hasMessageStop = true
		}
	}
	if errScan := scanner.Err(); errScan != nil {
		return errScan
	}
	if !hasData {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream returned empty stream response"}
	}
	if !hasMessageStart {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream stream response is missing message_start"}
	}
	if !hasMessageDelta {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream stream response ended before message completion"}
	}
	if !hasMessageStop {
		return statusErr{code: http.StatusBadGateway, msg: "claude executor: upstream stream response is missing message_stop"}
	}
	return nil
}
