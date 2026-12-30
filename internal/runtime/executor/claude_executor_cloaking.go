package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"
	"unicode/utf16"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	chatclaude "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/claude/openai/chat-completions"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

func resolveIncomingClaudeHeaders(ctx context.Context, incoming http.Header) http.Header {
	resolved := make(http.Header)
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		resolved = ginCtx.Request.Header.Clone()
	}
	for key, values := range incoming {
		resolved[key] = append([]string(nil), values...)
	}
	return resolved
}

func detectIncomingClaudeCodeRequest(ctx context.Context, incoming http.Header, payload []byte, countTokens bool, cfg *config.Config) (http.Header, helps.ClaudeCodeRequestDetection) {
	resolved := resolveIncomingClaudeHeaders(ctx, incoming)
	return resolved, helps.DetectClaudeCodeRequest(resolved, payload, countTokens, cfg)
}

// getWorkloadFromContext extracts workload identifier from the gin request headers.
func getWorkloadFromContext(ctx context.Context) string {
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		return strings.TrimSpace(ginCtx.GetHeader("X-CPA-Claude-Workload"))
	}
	return ""
}

// getCloakConfigFromAuth extracts cloak configuration from the auth's attributes,
// falling back to its stored metadata (the raw OAuth/token JSON). Returns
// (cloakMode, strictMode, sensitiveWords, cacheUserID); an empty cloakMode means
// the credential did not explicitly configure a mode.
func getCloakConfigFromAuth(auth *cliproxyauth.Auth) (cloakMode string, strictMode bool, sensitiveWords []string, cacheUserID bool) {
	if auth == nil {
		return "", false, nil, false
	}

	// lookupCloakAttr prefers the executor-facing Attributes, then falls back to the
	// raw metadata blob (e.g. the OAuth/token JSON) so file-based credentials can
	// carry cloak settings without a matching claude-api-key config entry.
	lookupCloakAttr := func(key string) string {
		if auth.Attributes != nil {
			if value := strings.TrimSpace(auth.Attributes[key]); value != "" {
				return value
			}
		}
		if value := claudeauth.ReadMetadataString(&auth.Metadata, key); value != "" {
			return strings.TrimSpace(value)
		}
		return ""
	}

	// An empty cloakMode means this credential did not explicitly configure a mode,
	// allowing the caller to fall back to the global/default behavior.
	cloakMode = lookupCloakAttr("cloak_mode")

	strictMode = strings.EqualFold(lookupCloakAttr("cloak_strict_mode"), "true")

	if wordsStr := lookupCloakAttr("cloak_sensitive_words"); wordsStr != "" {
		sensitiveWords = strings.Split(wordsStr, ",")
		for i := range sensitiveWords {
			sensitiveWords[i] = strings.TrimSpace(sensitiveWords[i])
		}
	}

	cacheUserID = strings.EqualFold(lookupCloakAttr("cloak_cache_user_id"), "true")

	return cloakMode, strictMode, sensitiveWords, cacheUserID
}

// injectFakeUserID generates and injects a fake user ID into the request metadata.
// When useCache is false, a new user ID is generated for every call.
func injectFakeUserID(ctx context.Context, payload []byte, apiKey string, useCache bool) ([]byte, error) {
	generateID := func() (string, error) {
		if useCache {
			return helps.CachedUserIDRequired(ctx, apiKey)
		}
		sessionID, errSessionID := helps.CachedSessionIDRequired(ctx, apiKey)
		if errSessionID != nil {
			return "", errSessionID
		}
		return helps.GenerateFakeUserIDWithSessionID(sessionID), nil
	}

	metadata := gjson.GetBytes(payload, "metadata")
	if !metadata.Exists() {
		userID, errUserID := generateID()
		if errUserID != nil {
			return nil, errUserID
		}
		payload, _ = sjson.SetBytes(payload, "metadata.user_id", userID)
		return payload, nil
	}

	existingUserID := gjson.GetBytes(payload, "metadata.user_id").String()
	if existingUserID == "" || !helps.IsValidUserID(existingUserID) {
		userID, errUserID := generateID()
		if errUserID != nil {
			return nil, errUserID
		}
		payload, _ = sjson.SetBytes(payload, "metadata.user_id", userID)
	}
	return payload, nil
}

// fingerprintSalt is the salt used by Claude Code to compute the 3-char build fingerprint.
const fingerprintSalt = "59cf53e54c78"

// computeFingerprint computes the 3-char build fingerprint that Claude Code embeds in cc_version.
// Algorithm: SHA256(salt + messageText[4] + messageText[7] + messageText[20] + version)[:3]
func computeFingerprint(messageText, version string) string {
	// JavaScript indexes UTF-16 code units; decoding also matches its UTF-8
	// replacement of an isolated surrogate before hashing.
	units := utf16.Encode([]rune(messageText))
	var sampled [3]uint16
	for i, index := range [...]int{4, 7, 20} {
		sampled[i] = '0'
		if index < len(units) {
			sampled[i] = units[index]
		}
	}
	input := fingerprintSalt + string(utf16.Decode(sampled[:])) + version
	h := sha256.Sum256([]byte(input))
	return hex.EncodeToString(h[:])[:3]
}

// generateBillingHeader creates the x-anthropic-billing-header text block that
// Claude Code prepends to its system prompt. cch is present only on signed paths.
func generateBillingHeader(cchSigning bool, version, messageText, entrypoint, workload string, isSubagent bool, prevReq, promptID string) string {
	if entrypoint == "" {
		entrypoint = "cli"
	}
	buildHash := computeFingerprint(messageText, version)
	var b strings.Builder
	b.WriteString("x-anthropic-billing-header: cc_version=")
	b.WriteString(version)
	b.WriteByte('.')
	b.WriteString(buildHash)
	b.WriteString("; cc_entrypoint=")
	b.WriteString(entrypoint)
	b.WriteByte(';')

	if cchSigning {
		b.WriteString(" cch=00000;")
	}
	if workload != "" {
		b.WriteString(" cc_workload=")
		b.WriteString(workload)
		b.WriteByte(';')
	}
	if isSubagent {
		b.WriteString(" cc_is_subagent=true;")
	}
	if cchSigning {
		if prevReq != "" {
			b.WriteString(" cc_prev_req=")
			b.WriteString(prevReq)
			b.WriteByte(';')
		}
		if promptID != "" {
			b.WriteString(" cc_prompt_id=")
			b.WriteString(promptID)
			b.WriteByte(';')
		}
	}
	return b.String()
}

func resolveClaudeContinuityTags(
	ctx context.Context,
	auth *cliproxyauth.Auth,
	incomingHeaders http.Header,
	payload []byte,
	confirmedClaudeCode bool,
	existingPrevReq, existingPromptID string,
) (prevReq, promptID string, cCtx helps.ClaudeContinuityContext, ok bool) {
	hasExecutionMetadata := helps.ClaudeExecutionMetadataFromContext(ctx)
	sessionID := helps.ClaudeSessionIDFromContext(ctx)
	if sessionID == "" && auth != nil {
		sessionID = helps.ClaudeAgentSessionUUIDForRequest(incomingHeaders, payload, payload, confirmedClaudeCode)
	}
	if sessionID == "" || auth == nil {
		return "", "", helps.ClaudeContinuityContext{}, false
	}

	credIdentity := claudeDiagnosticsCredentialIdentity(auth)
	isNewTurn := helps.IsClaudeNewPromptTurn(payload)
	scope := cliproxyauth.AccessScopeFromContext(ctx)
	localSessionKey := scope.LocalSessionKey(sessionID)
	continuityKey, seq, prevMsgID, storedPrevReq, storedPromptID := helps.BeginClaudeContinuity(credIdentity, localSessionKey, isNewTurn, existingPromptID)

	if existingPromptID != "" {
		promptID = existingPromptID
	} else if prevMsgID != "" && storedPromptID != "" && (hasExecutionMetadata || !isNewTurn) {
		promptID = storedPromptID
	} else if !hasExecutionMetadata {
		// The same authorized account can have different local record IDs on
		// different nodes. Keep the signed prefix stable for that replay owner
		// without sharing local continuity state or relaxing replay validation.
		promptScope := scope.ClaudePromptScope(auth, sessionID)
		if promptScope == "" {
			promptScope = continuityKey
		}
		promptID = helps.ClaudeDeterministicPromptID("cpa:prompt:" + promptScope + "\x00" + claudeBillingFingerprintMessageText(payload))
	} else {
		promptID = storedPromptID
	}

	if (hasExecutionMetadata || existingPrevReq != "") && storedPrevReq != "" {
		prevReq = storedPrevReq
	} else {
		prevReq = existingPrevReq
	}

	cCtx = helps.ClaudeContinuityContext{
		Key:         continuityKey,
		Sequence:    seq,
		PromptID:    promptID,
		Initialized: true,
	}
	if hasExecutionMetadata || existingPrevReq != "" {
		cCtx.PreviousMessageID = prevMsgID
		cCtx.PreviousRequestID = storedPrevReq
	} else {
		cCtx.PreviousMessageID = ""
		cCtx.PreviousRequestID = ""
	}
	return prevReq, promptID, cCtx, true
}

func claudeBillingFingerprintMessageText(payload []byte) string {
	idx := firstClaudeUserMessageIndex(payload)
	if idx < 0 {
		return ""
	}
	content := gjson.GetBytes(payload, fmt.Sprintf("messages.%d.content", idx))
	if content.Type == gjson.String {
		return content.String()
	}
	if content.IsArray() {
		messageText := ""
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() == "text" {
				text := part.Get("text").String()
				if remaining, stripped := stripLeadingClaudeCodeCurrentDateReminders(text); stripped {
					if strings.TrimSpace(remaining) == "" {
						return true
					}
					text = remaining
				}
				if !isClaudeCodeContextReminder(text) {
					messageText = text
					return false
				}
			}
			return true
		})
		return messageText
	}
	return ""
}

func claudeCCHFallbackBillingHeader(ctx context.Context, cfg *config.Config, payload []byte, entrypoint string) string {
	isProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(payload)
	prevReq, promptID := helps.ExtractClaudeBillingTags(payload)
	if !isProbeOrHelper {
		continuityCtx := helps.ClaudeContinuityContextFromContext(ctx)
		if prevReq == "" && continuityCtx != nil {
			prevReq = continuityCtx.PreviousRequestID
		}
		if promptID == "" && continuityCtx != nil {
			promptID = continuityCtx.PromptID
		}
	}
	incomingHeaders := resolveIncomingClaudeHeaders(ctx, helps.IncomingHeadersFromContext(ctx))
	isSubagent := helps.IsClaudeSubagentRequest(incomingHeaders, payload)
	return generateBillingHeader(
		true,
		helps.DefaultClaudeVersion(cfg),
		claudeBillingFingerprintMessageText(payload),
		entrypoint,
		getWorkloadFromContext(ctx),
		isSubagent,
		prevReq,
		promptID,
	)
}

const claudeCodeCLIIdentity = "You are Claude Code, Anthropic's official CLI for Claude."

const claudeCodeFableReportingOutcomes = `# Reporting outcomes

Report what actually happened, not what you intended. When you say something is done, sent, saved, fixed, or verified, that claim must rest on a result you observed in this session — tool output, the file as it now reads, the page as it now loads — not on what the step should have produced. If you did not check, say you did not check. If any step failed, was skipped, or came back different from what you expected, say so in the first sentence of your report, before anything else, even when the rest of the work succeeded. Never quietly work around a failure in a way that makes it look resolved; a problem the user can see is recoverable, one your summary hides is not. When you stop before the task is complete, your first line says so plainly and names what is left. Do not describe partial work as done, and do not let a summary read as more certain than the evidence behind it.`

func checkSystemInstructionsWithMode(payload []byte, strictMode bool) []byte {
	return checkSystemInstructionsWithSigningMode(payload, strictMode, false, helps.DefaultClaudeVersion(nil), "cli", "")
}

// checkSystemInstructionsWithSigningMode keeps the top-level system in Claude
// Code's minimal CLI shape. Each caller system block is preserved as a separate
// mid-conversation system message after the first user turn, where supported
// Claude models give it operator-level authority without changing the cached
// top-level prefix. The convenience wrapper retains API-key placement; runtime
// callers pass the credential-specific policy to the underlying helper.
func checkSystemInstructionsWithSigningMode(payload []byte, strictMode bool, cchSigning bool, version, entrypoint, workload string) []byte {
	return checkSystemInstructionsWithSigningModeAt(context.Background(), payload, strictMode, cchSigning, version, entrypoint, workload, time.Now(), false, "", "", true)
}

// isClaudeFable51Model reports whether the model is specifically Fable 5.1 / Mythos 5.1,
// matching native Claude Code 2.1.258 family/major/minor checks (AFo = {major:5, minor:1}).
func isClaudeFable51Model(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, target := range []string{"fable-5-1", "fable-5.1", "mythos-5-1", "mythos-5.1"} {
		idx := strings.Index(m, target)
		if idx != -1 {
			nextIdx := idx + len(target)
			if nextIdx >= len(m) || m[nextIdx] < '0' || m[nextIdx] > '9' {
				return true
			}
		}
	}
	return false
}

func checkSystemInstructionsWithSigningModeAt(
	ctx context.Context,
	payload []byte,
	strictMode bool,
	cchSigning bool,
	version, entrypoint, workload string,
	now time.Time,
	isSubagent bool,
	prevReq, promptID string,
	keepCallerSystemTopLevel bool,
) []byte {
	system := gjson.GetBytes(payload, "system")
	messageText := claudeBillingFingerprintMessageText(payload)

	billingText := generateBillingHeader(cchSigning, version, messageText, entrypoint, workload, isSubagent, prevReq, promptID)
	billingBlock := buildTextBlock(billingText, nil)
	agentBlock := buildTextBlock(claudeCodeCLIIdentity, &claudeCodeCacheControl)

	systemBlocks := []string{billingBlock, agentBlock}
	model := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "model").String()))
	if isClaudeFable51Model(model) && !helps.IsClaudeProbeOrHelperRequest(payload) {
		systemBlocks = append(systemBlocks, buildTextBlock(claudeCodeFableReportingOutcomes, nil))
	}
	payload, _ = sjson.SetRawBytes(payload, "system", []byte("["+strings.Join(systemBlocks, ",")+"]"))
	if strictMode {
		return injectClaudeCodeCurrentDate(payload, now)
	}

	forwardedSystemBlocks, controls := collectClaudeSystemBlocks(system, chatclaude.ChatSystemTurnsEnabled(ctx))
	if len(forwardedSystemBlocks) == 0 {
		return injectClaudeCodeCurrentDate(payload, now)
	}
	if claudeBodyHasAdvisorTool(payload) || claudeHistoryHasAdvisorCallOrResult(payload) {
		for _, block := range forwardedSystemBlocks {
			systemBlocks = append(systemBlocks, buildTextBlock(block, nil))
		}
		payload, _ = sjson.SetRawBytes(payload, "system", []byte("["+strings.Join(systemBlocks, ",")+"]"))
		return injectClaudeCodeCurrentDate(payload, now)
	}
	if claudeUsesLegacySystemReminder(payload) {
		payload = prependClaudeSystemRemindersToFirstUserMessage(payload, forwardedSystemBlocks)
	} else if keepCallerSystemTopLevel && claudeMidConversationSystemMessagesAtEnd(payload) {
		for _, block := range forwardedSystemBlocks {
			systemBlocks = append(systemBlocks, buildTextBlock(block, &claudeCodeCacheControl))
		}
		payload, _ = sjson.SetRawBytes(payload, "system", []byte("["+strings.Join(systemBlocks, ",")+"]"))
	} else {
		// Unknown and future model IDs optimistically use the authoritative
		// mid-conversation system role. Only empirically unsupported legacy IDs
		// stay on the user-reminder compatibility path.
		payload = insertClaudeSystemTurns(payload, forwardedSystemBlocks, controls)
	}
	return injectClaudeCodeCurrentDate(payload, now)
}

// relocateClaudeSystemPromptForCountTokens keeps a cloaked count_tokens request
// in Claude Code's measured shape, which carries only model, messages and tools.
// The Claude Code system blocks are therefore not installed here, but each caller
// system block still has to be accounted for, so it is relocated into messages
// using the same positional mapping as the Messages path. That keeps the counted
// tokens aligned with the request the caller is about to send while preventing a
// third-party system prompt from reaching Anthropic in the system slot.
func relocateClaudeSystemPromptForCountTokens(payload []byte, strictMode bool) []byte {
	return relocateClaudeSystemPromptForCountTokensWithPolicy(context.Background(), payload, strictMode, true)
}

func relocateClaudeSystemPromptForCountTokensWithPolicy(ctx context.Context, payload []byte, strictMode, keepCallerSystemTopLevel bool) []byte {
	system := gjson.GetBytes(payload, "system")
	if !system.Exists() {
		return payload
	}
	// Strict mode drops caller prompts on the Messages path, so it must not
	// reintroduce them here either.
	var forwardedSystemBlocks []string
	var controls []gjson.Result
	if !strictMode {
		forwardedSystemBlocks, controls = collectClaudeSystemBlocks(system, chatclaude.ChatSystemTurnsEnabled(ctx))
	}
	if len(forwardedSystemBlocks) == 0 {
		updated, _ := sjson.DeleteBytes(payload, "system")
		return updated
	}
	if claudeBodyHasAdvisorTool(payload) || claudeHistoryHasAdvisorCallOrResult(payload) {
		// Match Messages placement from the first advisor declaration so neither
		// path shifts message positions before or after the advisor call.
		blocks := make([]string, 0, len(forwardedSystemBlocks))
		for _, block := range forwardedSystemBlocks {
			blocks = append(blocks, buildTextBlock(block, nil))
		}
		updated, _ := sjson.SetRawBytes(payload, "system", []byte("["+strings.Join(blocks, ",")+"]"))
		return updated
	}
	updated, errDelete := sjson.DeleteBytes(payload, "system")
	if errDelete != nil {
		return payload
	}
	payload = updated
	if claudeUsesLegacySystemReminder(payload) {
		return prependClaudeSystemRemindersToFirstUserMessage(payload, forwardedSystemBlocks)
	}
	if keepCallerSystemTopLevel && claudeMidConversationSystemMessagesAtEnd(payload) {
		blocks := make([]string, 0, len(forwardedSystemBlocks))
		for _, block := range forwardedSystemBlocks {
			blocks = append(blocks, buildTextBlock(block, &claudeCodeCacheControl))
		}
		updated, _ := sjson.SetRawBytes(payload, "system", []byte("["+strings.Join(blocks, ",")+"]"))
		return updated
	}
	return insertClaudeSystemTurns(payload, forwardedSystemBlocks, controls)
}

// claudeLegacySystemReminderModels lists the official Anthropic model IDs and
// aliases that reject a mid-conversation role=system message. Entries mirror the
// "claude" provider in internal/registry/models/models.json plus Anthropic's own
// bare and "-latest" aliases. Other providers' synthetic IDs do not belong here.
var claudeLegacySystemReminderModels = map[string]struct{}{
	"claude-3-5-haiku-20241022":  {},
	"claude-3-5-haiku-latest":    {},
	"claude-3-7-sonnet-20250219": {},
	"claude-3-7-sonnet-latest":   {},
	"claude-haiku-4-5":           {},
	"claude-haiku-4-5-20251001":  {},
	"claude-opus-4":              {},
	"claude-opus-4-20250514":     {},
	"claude-opus-4-1":            {},
	"claude-opus-4-1-20250805":   {},
	"claude-opus-4-5":            {},
	"claude-opus-4-5-20251101":   {},
	"claude-opus-4-6":            {},
	"claude-opus-4-7":            {},
	"claude-sonnet-4":            {},
	"claude-sonnet-4-20250514":   {},
	"claude-sonnet-4-5":          {},
	"claude-sonnet-4-5-20250929": {},
	"claude-sonnet-4-6":          {},
}

func claudeUsesLegacySystemReminder(payload []byte) bool {
	model := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "model").String()))
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = model[slash+1:]
	}
	_, legacy := claudeLegacySystemReminderModels[model]
	return legacy
}

// claudeCallerSystemBlockError reports a caller system block that Claude cannot
// carry in any system slot. It is request-scoped: no other credential or upstream
// model can accept the same body, so the request must not be retried.
type claudeCallerSystemBlockError struct {
	statusErr
}

func (claudeCallerSystemBlockError) IsRequestScoped() bool {
	return true
}

func newClaudeCallerSystemBlockError(index int, blockType string) error {
	if blockType == "" {
		blockType = "unknown"
	}
	return claudeCallerSystemBlockError{statusErr{
		code: http.StatusBadRequest,
		msg: fmt.Sprintf("invalid_request_error: system.%d.type: Input should be 'text'. "+
			"System instructions support text only, but this block has type %q. "+
			"Move non-text content into a user message.", index, blockType),
	}}
}

// claudeMidSystemMessageModelError reports a mid-conversation
// {"role":"system"} turn addressed to a first-party model that cannot carry
// it. It is request-scoped for the same reason as claudeCallerSystemBlockError:
// the body is incompatible with the model rather than evidence of unhealthy
// credentials, so no credential should be cooled or retried.
type claudeMidSystemMessageModelError struct {
	statusErr
}

func (claudeMidSystemMessageModelError) IsRequestScoped() bool {
	return true
}

// The turn is not always the caller's. CPA normally reconciles a cloaked turn
// when a payload rule changes the model to legacy, but it deliberately gives up
// if the rule also rewrites the tracked messages and their provenance is no
// longer exact. The wording therefore states the model's requirement instead of
// assuming the caller created the turn.
func newClaudeMidSystemMessageModelError(model string) error {
	if model == "" {
		model = "unknown"
	}
	return claudeMidSystemMessageModelError{statusErr{
		code: http.StatusBadRequest,
		msg: fmt.Sprintf("invalid_request_error: role 'system' is not supported on this model. "+
			"Model %q predates mid-conversation system turns, so system instructions must "+
			"stay in the top-level system field for it.", model),
	}}
}

// validateClaudeMidSystemMessageModel rejects a request that pairs a legacy
// model with a caller's mid-conversation {"role":"system"} turn.
//
// Anthropic answers that pairing with a guaranteed rejection, verified on both
// /v1/messages and /v1/messages/count_tokens:
//
//	400 role 'system' is not supported on this model
//
// The native client never produces it either: it gates the turn on the model,
// which is also why claudeCodeCLIBetas withholds
// mid-conversation-system-2026-04-07 for these IDs. In 314 captured native
// requests the turn appears only on claude-opus-5 and claude-sonnet-5, and on
// none of the 43 requests addressed to a model in
// claudeLegacySystemReminderModels.
//
// Three conditions keep the check inside the evidence that produced it:
//
//   - firstPartyAnthropic, because the rejection was measured against
//     api.anthropic.com. A third-party gateway may map these model IDs onto
//     something that accepts the turn, and answering locally would also stop
//     failover to another credential or base URL.
//   - the pairing itself, so unknown and future model IDs stay optimistic in
//     the same way checkSystemInstructions treats them.
//
// Operators who prefer the turn folded into the system slot can still set
// rebuild_mid_system_message, which runs before this check.
//
// The error is request-scoped: the body/model pairing is invalid independently
// of first-party credential health, so no credential should be cooled or
// retried.
func validateClaudeMidSystemMessageModel(payload []byte, firstPartyAnthropic bool) error {
	if !firstPartyAnthropic {
		return nil
	}
	if !claudeUsesLegacySystemReminder(payload) || !claudePayloadHasMidSystemMessage(payload) {
		return nil
	}
	return newClaudeMidSystemMessageModelError(gjson.GetBytes(payload, "model").String())
}

// validateClaudeCallerSystemBlocks rejects caller system content that cannot keep
// its operator authority. Verified against api.anthropic.com on 2026-08-03: the
// top-level system field answers "system.<i>.type: Input should be 'text'" for
// image, document and unknown block types, and a role=system message answers
// "role 'system' supports text, tool_addition, and tool_removal blocks only".
// Cloaking relocates caller blocks into one of those two slots, so a non-text
// block has no destination. Failing here keeps the caller's instructions from
// being silently dropped, and costs no upstream attempt.
func validateClaudeCallerSystemBlocks(system gjson.Result) error {
	if !system.IsArray() {
		// A string system prompt is text by definition.
		return nil
	}
	var blockErr error
	index := 0
	system.ForEach(func(_, part gjson.Result) bool {
		if strings.TrimSpace(part.Get("type").String()) != "text" {
			blockErr = newClaudeCallerSystemBlockError(index, strings.TrimSpace(part.Get("type").String()))
			return false
		}
		index++
		return true
	})
	return blockErr
}

func collectForwardedClaudeSystemPromptBlocks(system gjson.Result) []string {
	texts, _ := collectClaudeSystemBlocks(system, false)
	return texts
}

// Keep each leading Chat instruction's cache boundary when relocating it
// next to in-place system turns. Other formats retain text-only matching.
func collectClaudeSystemBlocks(system gjson.Result, preserveCache bool) (texts []string, controls []gjson.Result) {
	appendText := func(text string, part gjson.Result) {
		if strings.TrimSpace(text) == "" || util.IsClaudeCodeAttributionSystemText(text) || text == claudeCodeCLIIdentity {
			return
		}
		texts = append(texts, text)
		if preserveCache {
			cc := part.Get("cache_control")
			if !isValidTopClaudeCacheControl(cc) {
				cc = gjson.Parse(`{"type":"ephemeral"}`)
			}
			controls = append(controls, cc)
		}
	}
	if system.IsArray() {
		system.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() == "text" {
				appendText(part.Get("text").String(), part)
			}
			return true
		})
	} else if system.Type == gjson.String {
		appendText(system.String(), gjson.Result{})
	}
	return texts, controls
}

// buildTextBlock constructs a JSON text block with JSON.stringify-compatible
// HTML characters. encoding/json's default \u003c escaping would change the
// exact currentDate bytes and therefore the final CCH.
func buildTextBlock(text string, cacheControl *claudeCacheControl) string {
	block := `{"type":"text","text":` + marshalJSONStringWithoutHTMLEscape(text)
	if cacheControl != nil && cacheControl.Type != "" {
		block += `,"cache_control":{"type":` + marshalJSONStringWithoutHTMLEscape(cacheControl.Type)
		if cacheControl.TTL != "" {
			block += `,"ttl":` + marshalJSONStringWithoutHTMLEscape(cacheControl.TTL)
		}
		block += "}"
	}
	return block + "}"
}

func marshalJSONStringWithoutHTMLEscape(value string) string {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(encoded.String(), "\n")
}

func prependClaudeSystemRemindersToFirstUserMessage(payload []byte, texts []string) []byte {
	firstUserIdx := firstClaudeUserMessageIndex(payload)
	if firstUserIdx < 0 || len(texts) == 0 {
		return payload
	}

	reminderTexts := make([]string, 0, len(texts))
	for _, text := range texts {
		reminderTexts = append(reminderTexts, claudeCallerSystemReminder(text))
	}

	contentPath := fmt.Sprintf("messages.%d.content", firstUserIdx)
	content := gjson.GetBytes(payload, contentPath)
	if content.IsArray() {
		blocks := content.Array()
		existing := make(map[string]int, len(blocks))
		for _, block := range blocks {
			if block.Get("type").String() == "text" {
				existing[block.Get("text").String()]++
			}
		}

		reminderBlocks := make([]string, 0, len(reminderTexts))
		for _, reminderText := range reminderTexts {
			if existing[reminderText] > 0 {
				existing[reminderText]--
				continue
			}
			reminderBlocks = append(reminderBlocks, buildTextBlock(reminderText, nil))
		}
		if len(reminderBlocks) == 0 {
			return payload
		}

		insertAt := 0
		for insertAt < len(blocks) && blocks[insertAt].Get("type").String() == "tool_result" {
			insertAt++
		}
		rawBlocks := make([]string, 0, len(blocks)+len(reminderBlocks))
		for idx, block := range blocks {
			if idx == insertAt {
				rawBlocks = append(rawBlocks, reminderBlocks...)
			}
			rawBlocks = append(rawBlocks, block.Raw)
		}
		if insertAt == len(blocks) {
			rawBlocks = append(rawBlocks, reminderBlocks...)
		}
		payload, _ = sjson.SetRawBytes(payload, contentPath, []byte("["+strings.Join(rawBlocks, ",")+"]"))
	} else if content.Type == gjson.String {
		rawBlocks := make([]string, 0, len(reminderTexts)+1)
		for _, reminderText := range reminderTexts {
			rawBlocks = append(rawBlocks, buildTextBlock(reminderText, nil))
		}
		rawBlocks = append(rawBlocks, buildTextBlock(content.String(), nil))
		payload, _ = sjson.SetRawBytes(payload, contentPath, []byte("["+strings.Join(rawBlocks, ",")+"]"))
	}
	return payload
}

func claudeCallerSystemReminder(text string) string {
	var reminder strings.Builder
	reminder.WriteString("<system-reminder>\n")
	reminder.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		reminder.WriteByte('\n')
	}
	reminder.WriteString("</system-reminder>")
	return reminder.String()
}

// claudeHistoryHasAdvisorCallOrResult reports whether messages contains an advisor
// tool invocation (server_tool_use) or advisor result (advisor_tool_result /
// advisor_redacted_result). Anthropic cryptographically binds the encrypted
// advisor result to the conversation layout; any mid-conversation system splice
// shifts message indices and causes upstream 400 errors.
func claudeHistoryHasAdvisorCallOrResult(payload []byte) bool {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return false
	}
	for _, msg := range messages.Array() {
		content := msg.Get("content")
		if content.IsArray() {
			for _, block := range content.Array() {
				blockType := block.Get("type").String()
				switch blockType {
				case "advisor_tool_result", "advisor_redacted_result":
					return true
				case "server_tool_use":
					if block.Get("name").String() == "advisor" {
						return true
					}
				case "tool_result":
					inner := block.Get("content")
					if inner.IsArray() {
						for _, b := range inner.Array() {
							if b.Get("type").String() == "advisor_redacted_result" {
								return true
							}
						}
					} else if inner.IsObject() {
						if inner.Get("type").String() == "advisor_redacted_result" {
							return true
						}
					}
				}
			}
		} else if content.IsObject() {
			blockType := content.Get("type").String()
			if blockType == "advisor_tool_result" || blockType == "advisor_redacted_result" {
				return true
			}
		}
	}
	return false
}

func claudeMidConversationSystemMessagesAtEnd(payload []byte) bool {
	firstUserIdx := firstClaudeUserMessageIndex(payload)
	if firstUserIdx < 0 {
		return false
	}

	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return false
	}
	messageBlocks := messages.Array()
	insertAt := helps.ClaudeLeadingUserRunEnd(messageBlocks, firstUserIdx)
	return insertAt == len(messageBlocks) || insertAt > firstUserIdx+1
}

func insertClaudeMidConversationSystemMessages(payload []byte, texts []string) []byte {
	return insertClaudeSystemTurns(payload, texts, nil)
}

func insertClaudeSystemTurns(payload []byte, texts []string, controls []gjson.Result) []byte {
	firstUserIdx := firstClaudeUserMessageIndex(payload)
	if firstUserIdx < 0 || len(texts) == 0 {
		return payload
	}

	messages := gjson.GetBytes(payload, "messages")
	if !messages.IsArray() {
		return payload
	}
	messageBlocks := messages.Array()
	insertAt := helps.ClaudeLeadingUserRunEnd(messageBlocks, firstUserIdx)
	if len(messageBlocks)-insertAt >= len(texts) {
		matches := true
		for idx, text := range texts {
			message := messageBlocks[insertAt+idx]
			if message.Get("role").String() != "system" || claudeMessageContentText(message.Get("content")) != text {
				matches = false
				break
			}
			if controls != nil && (message.Get("content.#").Int() != 1 ||
				!reflect.DeepEqual(message.Get("content.0.cache_control").Value(), controls[idx].Value())) {
				matches = false
				break
			}
		}
		if matches {
			return payload
		}
	}

	systemMessages := make([]string, 0, len(texts))
	for idx, text := range texts {
		block := buildTextBlock(text, &claudeCodeCacheControl)
		if controls != nil {
			block, _ = sjson.SetRaw(block, "cache_control", controls[idx].Raw)
		}
		content := "[" + block + "]"
		systemMessages = append(systemMessages, `{"role":"system","content":`+content+"}")
	}
	rawMessages := make([]string, 0, len(messageBlocks)+len(systemMessages))
	for idx, message := range messageBlocks {
		if idx == insertAt {
			rawMessages = append(rawMessages, systemMessages...)
		}
		rawMessages = append(rawMessages, message.Raw)
	}
	if insertAt == len(messageBlocks) {
		rawMessages = append(rawMessages, systemMessages...)
	}
	payload, _ = sjson.SetRawBytes(payload, "messages", []byte("["+strings.Join(rawMessages, ",")+"]"))
	return payload
}

func claudeMessageContentText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return ""
	}
	var parts []string
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").String() == "text" {
			parts = append(parts, block.Get("text").String())
		}
		return true
	})
	return strings.Join(parts, "\n\n")
}

// claudeCodeSystemPlacementState identifies only the role=system turns that CPA
// itself inserted while cloaking. Caller-owned turns are deliberately excluded:
// if one is paired with a legacy model, validateClaudeMidSystemMessageModel must
// still return 400 instead of silently rewriting the caller's wire.
type claudeCodeSystemPlacementState struct {
	insertAt    int
	insertedRaw []string
	texts       []string
}

// captureClaudeCodeSystemPlacement records CPA's modern-model system placement
// immediately after cloaking. The message-count increase is part of the proof:
// insertClaudeMidConversationSystemMessages returns without inserting when the
// same turns already exist, and those pre-existing turns belong to the caller.
func captureClaudeCodeSystemPlacement(before, after []byte, cloaked bool) claudeCodeSystemPlacementState {
	if !cloaked || claudeUsesLegacySystemReminder(before) {
		return claudeCodeSystemPlacementState{}
	}
	texts := collectForwardedClaudeSystemPromptBlocks(gjson.GetBytes(before, "system"))
	if len(texts) == 0 {
		return claudeCodeSystemPlacementState{}
	}

	beforeMessages := gjson.GetBytes(before, "messages").Array()
	afterMessages := gjson.GetBytes(after, "messages").Array()
	if len(afterMessages) != len(beforeMessages)+len(texts) {
		return claudeCodeSystemPlacementState{}
	}
	firstUserIdx := firstClaudeUserMessageIndex(before)
	if firstUserIdx < 0 {
		return claudeCodeSystemPlacementState{}
	}
	insertAt := helps.ClaudeLeadingUserRunEnd(beforeMessages, firstUserIdx)
	if insertAt+len(texts) > len(afterMessages) {
		return claudeCodeSystemPlacementState{}
	}

	insertedRaw := make([]string, len(texts))
	for idx, text := range texts {
		message := afterMessages[insertAt+idx]
		if message.Get("role").String() != "system" || claudeMessageContentText(message.Get("content")) != text {
			return claudeCodeSystemPlacementState{}
		}
		insertedRaw[idx] = message.Raw
	}
	return claudeCodeSystemPlacementState{
		insertAt:    insertAt,
		insertedRaw: insertedRaw,
		texts:       append([]string(nil), texts...),
	}
}

// reconcileClaudeCodeSystemPlacementAfterPayload repairs an otherwise stale
// placement decision when payload rules change the final model from modern to
// legacy. It removes only the exact contiguous turns captured above and replays
// their text through the existing legacy <system-reminder> path. If any payload
// rule also changed those messages, reconciliation fails closed and leaves the
// final validation guard to return 400.
func reconcileClaudeCodeSystemPlacementAfterPayload(payload []byte, state claudeCodeSystemPlacementState) []byte {
	if len(state.insertedRaw) == 0 || !claudeUsesLegacySystemReminder(payload) {
		return payload
	}
	messages := gjson.GetBytes(payload, "messages").Array()
	if state.insertAt < 0 || state.insertAt+len(state.insertedRaw) > len(messages) {
		return payload
	}
	for idx, raw := range state.insertedRaw {
		if messages[state.insertAt+idx].Raw != raw {
			return payload
		}
	}

	rawMessages := make([]string, 0, len(messages)-len(state.insertedRaw))
	for idx, message := range messages {
		if idx >= state.insertAt && idx < state.insertAt+len(state.insertedRaw) {
			continue
		}
		rawMessages = append(rawMessages, message.Raw)
	}
	updated, errSet := sjson.SetRawBytes(payload, "messages", []byte("["+strings.Join(rawMessages, ",")+"]"))
	if errSet != nil {
		return payload
	}
	return prependClaudeSystemRemindersToFirstUserMessage(updated, state.texts)
}

type claudeCodeFableState struct {
	injectedFallbacks bool
	injectedDisplay   bool
	injectedReporting bool
}

func hasFableReportingBlock(body []byte) bool {
	system := gjson.GetBytes(body, "system")
	if !system.IsArray() {
		str := strings.ReplaceAll(system.String(), "\u200B", "")
		return str == claudeCodeFableReportingOutcomes || strings.Contains(str, claudeCodeFableReportingOutcomes)
	}
	for _, blk := range system.Array() {
		text := strings.ReplaceAll(blk.Get("text").String(), "\u200B", "")
		if text == claudeCodeFableReportingOutcomes {
			return true
		}
	}
	return false
}

func captureClaudeCodeFableState(before, after []byte, cloaked bool) claudeCodeFableState {
	if !cloaked || len(before) == 0 || len(after) == 0 {
		return claudeCodeFableState{}
	}
	return claudeCodeFableState{
		injectedFallbacks: !gjson.GetBytes(before, "fallbacks").Exists() && gjson.GetBytes(after, "fallbacks").Exists(),
		injectedDisplay:   !gjson.GetBytes(before, "thinking.display").Exists() && gjson.GetBytes(after, "thinking.display").Exists(),
		injectedReporting: !hasFableReportingBlock(before) && hasFableReportingBlock(after),
	}
}

// reconcileClaudeCodeFableModelAfterPayload reconciles model-specific additions
// (Opus fallback, thinking.display=updates, and # Reporting outcomes system block)
// if payload rules rewrite the request model between Fable 5.1 and non-Fable models.
func reconcileClaudeCodeFableModelAfterPayload(
	body []byte,
	fableState claudeCodeFableState,
	payloadTouchedFallbacks bool,
	payloadTouchedDisplay bool,
	cloaked bool,
	isProbeOrHelper bool,
) []byte {
	if !cloaked || len(body) == 0 {
		return body
	}

	// Probes and helpers must never carry Fable additions (Opus fallback, display=updates, reporting block)
	if isProbeOrHelper {
		if fableState.injectedFallbacks && !payloadTouchedFallbacks {
			body, _ = sjson.DeleteBytes(body, "fallbacks")
		}
		if fableState.injectedDisplay && !payloadTouchedDisplay {
			body, _ = sjson.DeleteBytes(body, "thinking.display")
		}
		if fableState.injectedReporting {
			system := gjson.GetBytes(body, "system")
			if system.IsArray() {
				blocks := make([]string, 0, len(system.Array()))
				removed := false
				for _, blk := range system.Array() {
					if strings.ReplaceAll(blk.Get("text").String(), "\u200B", "") == claudeCodeFableReportingOutcomes {
						removed = true
						continue
					}
					blocks = append(blocks, blk.Raw)
				}
				if removed {
					body, _ = sjson.SetRawBytes(body, "system", []byte("["+strings.Join(blocks, ",")+"]"))
				}
			} else if strings.ReplaceAll(system.String(), "\u200B", "") == claudeCodeFableReportingOutcomes {
				body, _ = sjson.DeleteBytes(body, "system")
			}
		}
		return body
	}
	currentModel := strings.ToLower(strings.TrimSpace(gjson.GetBytes(body, "model").String()))

	if isClaudeFable51Model(currentModel) {
		// Non-Fable rewritten to Fable 5.1 (or original Fable 5.1): attach Fable additions
		// unless matching payload rules explicitly configured or filtered them.
		if !gjson.GetBytes(body, "fallbacks").Exists() && !payloadTouchedFallbacks {
			body, _ = sjson.SetRawBytes(body, "fallbacks", []byte(`[{"model":"claude-opus-5"}]`))
		}
		if gjson.GetBytes(body, "thinking").Exists() {
			thinkingType := gjson.GetBytes(body, "thinking.type").String()
			if thinkingType == "adaptive" && !gjson.GetBytes(body, "thinking.display").Exists() && !payloadTouchedDisplay {
				body, _ = sjson.SetBytes(body, "thinking.display", "updates")
			} else if thinkingType != "adaptive" && fableState.injectedDisplay && !payloadTouchedDisplay {
				body, _ = sjson.DeleteBytes(body, "thinking.display")
			}
		} else if fableState.injectedDisplay && !payloadTouchedDisplay {
			body, _ = sjson.DeleteBytes(body, "thinking.display")
		}
		if !hasFableReportingBlock(body) && !helps.ClaudeThreadContinues(body) {
			system := gjson.GetBytes(body, "system")
			if system.IsArray() {
				blocks := make([]string, 0, len(system.Array())+1)
				for _, blk := range system.Array() {
					blocks = append(blocks, blk.Raw)
				}
				blocks = append(blocks, buildTextBlock(claudeCodeFableReportingOutcomes, nil))
				body, _ = sjson.SetRawBytes(body, "system", []byte("["+strings.Join(blocks, ",")+"]"))
			} else if system.Type == gjson.String {
				str := system.String()
				blocks := []string{
					buildTextBlock(str, nil),
					buildTextBlock(claudeCodeFableReportingOutcomes, nil),
				}
				body, _ = sjson.SetRawBytes(body, "system", []byte("["+strings.Join(blocks, ",")+"]"))
			} else if !system.Exists() {
				blocks := []string{
					buildTextBlock(claudeCodeFableReportingOutcomes, nil),
				}
				body, _ = sjson.SetRawBytes(body, "system", []byte("["+strings.Join(blocks, ",")+"]"))
			}
		}
		return body
	}

	// Target model is Non-Fable 5.1:
	// Only delete fallbacks if CPA automatically injected it and matching payload rules did NOT explicitly configure/modify it
	if fableState.injectedFallbacks && !payloadTouchedFallbacks {
		body, _ = sjson.DeleteBytes(body, "fallbacks")
	}
	if fableState.injectedDisplay && !payloadTouchedDisplay {
		body, _ = sjson.DeleteBytes(body, "thinking.display")
	}

	// Remove Reporting outcomes if CPA automatically injected it
	if fableState.injectedReporting {
		system := gjson.GetBytes(body, "system")
		if system.IsArray() {
			blocks := make([]string, 0, len(system.Array()))
			removed := false
			for _, blk := range system.Array() {
				if strings.ReplaceAll(blk.Get("text").String(), "\u200B", "") == claudeCodeFableReportingOutcomes {
					removed = true
					continue
				}
				blocks = append(blocks, blk.Raw)
			}
			if removed {
				body, _ = sjson.SetRawBytes(body, "system", []byte("["+strings.Join(blocks, ",")+"]"))
			}
		} else if strings.ReplaceAll(system.String(), "\u200B", "") == claudeCodeFableReportingOutcomes {
			body, _ = sjson.DeleteBytes(body, "system")
		}
	}
	return body
}

// claudeCodeLocalDate reproduces Claude Code's wcs() helper:
// new Date(), local calendar fields, and zero-padded YYYY-MM-DD components
// (identical in the measured 2.1.220 and 2.1.252 clients).
func claudeCodeLocalDate(now time.Time) string {
	year, month, day := now.Date()
	return fmt.Sprintf("%04d-%02d-%02d", year, int(month), day)
}

func claudeCodeCurrentTime(cfg *config.Config, auth *cliproxyauth.Auth) time.Time {
	return time.Now().In(claudeCodeTimezone(cfg, auth))
}

func claudeCodeTimezone(cfg *config.Config, auth *cliproxyauth.Auth) *time.Location {
	if timezone := claudeCredentialTimezone(auth); timezone != "" {
		if location, errLocation := time.LoadLocation(timezone); errLocation == nil {
			return location
		}
	}
	if cfg == nil {
		return time.Local
	}
	timezone := strings.TrimSpace(cfg.ClaudeHeaderDefaults.Timezone)
	if timezone == "" {
		return time.Local
	}
	location, errLocation := time.LoadLocation(timezone)
	if errLocation != nil {
		return time.Local
	}
	return location
}

func claudeCredentialTimezone(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if timezone := strings.TrimSpace(auth.Attributes["timezone"]); timezone != "" {
			return timezone
		}
	}
	return strings.TrimSpace(claudeauth.ReadMetadataString(&auth.Metadata, "timezone"))
}

func claudeCodeCurrentDateReminder(now time.Time) string {
	return fmt.Sprintf(`<system-reminder>
As you answer the user's questions, you can use the following context:
# currentDate
Today's date is %s.

      IMPORTANT: this context may or may not be relevant to your tasks. You should not respond to this context unless it is highly relevant to your task.
</system-reminder>

`, claudeCodeLocalDate(now))
}

func firstClaudeUserMessageIndex(payload []byte) int {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return -1
	}

	firstUserIdx := -1
	messages.ForEach(func(idx, msg gjson.Result) bool {
		if msg.Get("role").String() == "user" {
			firstUserIdx = int(idx.Int())
			return false
		}
		return true
	})
	return firstUserIdx
}

func isClaudeCodeContextReminder(text string) bool {
	return strings.HasPrefix(text, "<system-reminder>") && strings.Contains(text, "</system-reminder>")
}

func isClaudeCodeCurrentDateReminder(text string) bool {
	return strings.HasPrefix(text, "<system-reminder>\nAs you answer the user's questions, you can use the following context:\n# currentDate\nToday's date is ")
}

func stripLeadingClaudeCodeCurrentDateReminders(raw string) (string, bool) {
	remaining := raw
	stripped := false
	const closingTag = "</system-reminder>"
	for isClaudeCodeCurrentDateReminder(remaining) {
		endIdx := strings.Index(remaining, closingTag)
		if endIdx < 0 {
			return remaining, stripped
		}
		stripped = true
		remaining = strings.TrimLeft(remaining[endIdx+len(closingTag):], "\r\n")
	}
	return remaining, stripped
}

func injectClaudeCodeCurrentDate(payload []byte, now time.Time) []byte {
	firstUserIdx := firstClaudeUserMessageIndex(payload)
	if firstUserIdx < 0 {
		return payload
	}

	contentPath := fmt.Sprintf("messages.%d.content", firstUserIdx)
	content := gjson.GetBytes(payload, contentPath)
	dateText := claudeCodeCurrentDateReminder(now)
	dateBlock := buildTextBlock(dateText, nil)

	if content.Type == gjson.String {
		var userCC *claudeCacheControl = &claudeCodeCacheControl
		if strings.TrimSpace(content.String()) == "" {
			userCC = nil
		}
		userBlock := buildTextBlock(content.String(), userCC)
		newArray := "[" + dateBlock + "," + userBlock + "]"
		payload, _ = sjson.SetRawBytes(payload, contentPath, []byte(newArray))
		return payload
	}
	if !content.IsArray() {
		return payload
	}

	blocks := content.Array()
	rawBlocks := make([]string, 0, len(blocks)+1)
	actualTextCached := false
	for _, block := range blocks {
		raw := block.Raw
		if block.Get("type").String() == "text" {
			text := block.Get("text").String()
			if remaining, stripped := stripLeadingClaudeCodeCurrentDateReminders(text); stripped {
				if strings.TrimSpace(remaining) == "" {
					continue
				}
				updated, errSet := sjson.SetRaw(raw, "text", marshalJSONStringWithoutHTMLEscape(remaining))
				if errSet != nil {
					return payload
				}
				raw, text = updated, remaining
			}
			if !actualTextCached && !isClaudeCodeContextReminder(text) && strings.TrimSpace(text) != "" {
				// Only a split reminder inherits the original block's explicit TTL.
				if raw == block.Raw || !isValidTopClaudeCacheControl(block.Get("cache_control")) {
					raw = withEphemeralCacheControl(raw)
				}
				rawBlocks = append(rawBlocks, raw)
				actualTextCached = true
				continue
			}
		}
		rawBlocks = append(rawBlocks, raw)
	}

	// Anthropic requires the user message following an assistant tool_use turn
	// to lead with its tool_result blocks, so the reminder goes after them.
	// Every other content shape keeps the native first-block placement.
	insertAt := 0
	for insertAt < len(rawBlocks) && gjson.Parse(rawBlocks[insertAt]).Get("type").String() == "tool_result" {
		insertAt++
	}
	rawBlocks = append(rawBlocks, "")
	copy(rawBlocks[insertAt+1:], rawBlocks[insertAt:])
	rawBlocks[insertAt] = dateBlock
	payload, _ = sjson.SetRawBytes(payload, contentPath, []byte("["+strings.Join(rawBlocks, ",")+"]"))
	return payload
}

// claudeCodeContextManagement is the context_management object Claude Code
// sends on every Messages request, captured 2026-08-01 from an isolated 2.1.220
// profile talking to api.anthropic.com and re-verified unchanged on 2.1.252
// captures. keep:"all" retains every thinking block, so replicating the client's
// exact value cannot produce upstream behaviour the real client does not already
// get.
const claudeCodeContextManagement = `{"edits":[{"type":"clear_thinking_20251015","keep":"all"}]}`

// claudeThinkingAcceptsClearThinking reports whether the payload's thinking
// value allows the clear_thinking_20251015 strategy. Anthropic rejects the
// request outright otherwise:
//
//	`clear_thinking_20251015` strategy requires `thinking` to be enabled or adaptive
//
// An absent thinking field is therefore just as ineligible as an explicit
// {"type":"disabled"}, which is why this checks for the accepted values rather
// than excluding the disabled one.
func claudeThinkingAcceptsClearThinking(payload []byte) bool {
	switch gjson.GetBytes(payload, "thinking.type").String() {
	case "enabled", "adaptive":
		return true
	default:
		return false
	}
}

// injectClaudeCodeContextManagement supplies context_management when the caller
// omitted it. CPA already claims context-management-2025-06-27 in Anthropic-Beta,
// so a missing body field is an observable inconsistency with the real client. A
// caller that sent its own object keeps it untouched.
func injectClaudeCodeContextManagement(payload []byte) ([]byte, bool) {
	if gjson.GetBytes(payload, "context_management").Exists() {
		return payload, false
	}
	if !claudeThinkingAcceptsClearThinking(payload) {
		return payload, false
	}
	updated, err := sjson.SetRawBytes(payload, "context_management", []byte(claudeCodeContextManagement))
	if err != nil {
		return payload, false
	}
	return updated, true
}

type claudeCodeContextManagementState struct {
	eligible              bool
	callerOwned           bool
	automaticallyInjected bool
	payloadRuleTouched    bool
}

// reconcileClaudeCodeContextManagement resolves automatic ownership after all
// payload rules and forced tool-choice processing have completed.
func reconcileClaudeCodeContextManagement(payload []byte, state claudeCodeContextManagementState) []byte {
	contextManagement := gjson.GetBytes(payload, "context_management")

	// Any thinking value the strategy does not accept must drop an object CPA
	// injected itself. disableThinkingIfToolChoiceForced deletes the whole
	// thinking field after injection, so this also covers a request that was
	// still eligible when injectClaudeCodeContextManagement ran.
	if !claudeThinkingAcceptsClearThinking(payload) {
		if state.callerOwned || !state.automaticallyInjected || state.payloadRuleTouched {
			return payload
		}
		if contextManagement.Raw != claudeCodeContextManagement {
			return payload
		}
		updated, err := sjson.DeleteBytes(payload, "context_management")
		if err != nil {
			return payload
		}
		return updated
	}

	if !state.eligible || state.callerOwned || state.payloadRuleTouched || contextManagement.Exists() {
		return payload
	}
	updated, err := sjson.SetRawBytes(payload, "context_management", []byte(claudeCodeContextManagement))
	if err != nil {
		return payload
	}
	return updated
}

// withEphemeralCacheControl stamps the native Claude Code default cache marker
// {"type":"ephemeral"} onto a content block. A 1h ttl is not part of the default
// shape; upgradeClaudeCacheControlTTL adds it for the credentials native uses it
// on, after all placement decisions are final.
func withEphemeralCacheControl(rawBlock string) string {
	updated, err := sjson.SetRawBytes([]byte(rawBlock), "cache_control", []byte(`{"type":"ephemeral"}`))
	if err != nil {
		return rawBlock
	}
	return string(updated)
}

type claudeWirePolicy struct {
	OAuth                bool // real OAuth token runtime identity
	ProfileClaudeCodeCLI bool // request fingerprint looks like Claude Code CLI
	ConfirmedClaudeCode  bool
	Cloak                bool
	AutoCloak            bool
}

type claudeCloakSettings struct {
	strictMode     bool
	sensitiveWords []string
	cacheUserID    bool
}

func resolveClaudeWirePolicy(cfg *config.Config, auth *cliproxyauth.Auth, apiKey string, confirmedClaudeCode bool) (claudeWirePolicy, claudeCloakSettings) {
	cloakCfg := resolveClaudeKeyCloakConfig(cfg, auth)
	attrMode, attrStrict, attrWords, attrCache := getCloakConfigFromAuth(auth)

	cloakMode := "auto"
	if cfg != nil && cfg.DisableClaudeCloakMode {
		cloakMode = "never"
	}
	settings := claudeCloakSettings{
		strictMode:     attrStrict,
		sensitiveWords: attrWords,
		cacheUserID:    attrCache,
	}
	if attrMode != "" {
		cloakMode = attrMode
	}
	if cloakCfg != nil {
		if mode := strings.TrimSpace(cloakCfg.Mode); mode != "" {
			cloakMode = mode
		}
		if cloakCfg.StrictMode {
			settings.strictMode = true
		}
		if len(cloakCfg.SensitiveWords) > 0 {
			settings.sensitiveWords = cloakCfg.SensitiveWords
		}
		if cloakCfg.CacheUserID != nil {
			settings.cacheUserID = *cloakCfg.CacheUserID
		}
	}

	fp := resolveClaudeFingerprintPolicy(cfg, auth, apiKey)
	cloakConfigured := cloakCfg != nil || attrMode != "" || attrStrict || len(attrWords) > 0 || attrCache
	policy := claudeWirePolicy{
		OAuth:                fp.AuthIsOAuthToken,
		ProfileClaudeCodeCLI: fp.ProfileClaudeCodeCLI,
		ConfirmedClaudeCode:  confirmedClaudeCode,
		Cloak:                fp.ProfileClaudeCodeCLI || cloakConfigured,
	}
	switch strings.ToLower(strings.TrimSpace(cloakMode)) {
	case "always":
		// Request fingerprints are caller-controlled compatibility signals. An
		// explicit operator policy must not be bypassed by mimicking native headers.
		policy.Cloak = true
	case "never":
		policy.Cloak = false
	default:
		// Auto applies the CLI cloak only to real Claude OAuth credentials,
		// explicit fingerprint-profile opt-ins, or credentials with explicit cloak
		// settings. Recognized native clients retain their measured shape in auto.
		policy.Cloak = policy.Cloak && !confirmedClaudeCode
		policy.AutoCloak = true
	}
	return policy, settings
}

func preserveClaudeCallerCache(body []byte, policy claudeWirePolicy, settings claudeCloakSettings, nativePrefix, callerManaged bool) bool {
	if !policy.AutoCloak || settings.strictMode || len(settings.sensitiveWords) != 0 || settings.cacheUserID {
		return false
	}
	// Changing a cache preference must not change the prompt that Messages
	// consumes or count_tokens measures. This includes no caching at all.
	if callerManaged {
		return true
	}
	if !nativePrefix || isValidTopClaudeCacheControl(gjson.GetBytes(body, "cache_control")) {
		return false
	}
	if callerClaudeSingleUserTurn(body) {
		return countCacheControls(body) > 0
	}
	callerCache := false
	forEachClaudeCacheControlBlock(body, func(_ string, block gjson.Result) {
		cacheControl := block.Get("cache_control")
		ttl := cacheControl.Get("ttl").String()
		if isValidTopClaudeCacheControl(cacheControl) && (ttl == "5m" || ttl == "1h") {
			callerCache = true
		}
	})
	return callerCache
}

// applyCloaking applies the shared Messages/count_tokens wire policy. The
// returned boolean reports whether cloaking ran.
func applyCloaking(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	payload []byte,
	apiKey string,
	confirmedClaudeCode bool,
	cchSigning bool,
) ([]byte, bool, error) {
	return applyCloakingInternal(ctx, cfg, auth, payload, apiKey, confirmedClaudeCode, cchSigning, true, false, false, nil)
}

func applyCloakingInternal(
	ctx context.Context,
	cfg *config.Config,
	auth *cliproxyauth.Auth,
	payload []byte,
	apiKey string,
	confirmedClaudeCode bool,
	cchSigning bool,
	obfuscateSensitiveWords bool,
	nativePrefix, callerManaged bool,
	dateGeneratedAt *time.Time,
) ([]byte, bool, error) {
	policy, settings := resolveClaudeWirePolicy(cfg, auth, apiKey, confirmedClaudeCode)
	// Auto may keep a native caller's cache prefix verbatim. Final OAuth
	// identity and CCH processing still runs at the outbound Messages boundary.
	if !policy.Cloak || preserveClaudeCallerCache(payload, policy, settings, nativePrefix, callerManaged) {
		return payload, false, nil
	}
	// A continuation inherits its system and tools from the stored thread.
	// Rebuilding the prefix here makes an otherwise valid request invalid.
	if helps.ClaudeThreadContinues(payload) {
		if obfuscateSensitiveWords && len(settings.sensitiveWords) > 0 {
			payload = helps.ObfuscateSensitiveWords(payload, helps.BuildSensitiveWordMatcher(settings.sensitiveWords))
		}
		return payload, true, nil
	}
	// Strict mode drops caller system prompts entirely, so nothing needs a
	// destination and an unusable block cannot lose information.
	if !settings.strictMode {
		if errSystem := validateClaudeCallerSystemBlocks(gjson.GetBytes(payload, "system")); errSystem != nil {
			return nil, false, errSystem
		}
	}

	billingVersion := helps.DefaultClaudeVersion(cfg)
	workload := getWorkloadFromContext(ctx)

	isProbeOrHelper := helps.IsClaudeProbeOrHelperRequest(payload)
	isSubagent := false
	prevReq := ""
	promptID := ""
	var incomingHeaders http.Header
	if !isProbeOrHelper {
		incomingHeaders = resolveIncomingClaudeHeaders(ctx, helps.IncomingHeadersFromContext(ctx))
		isSubagent = helps.IsClaudeSubagentRequest(incomingHeaders, payload)
		existingPrevReq, existingPromptID := helps.ExtractClaudeBillingTags(payload)

		var cCtx helps.ClaudeContinuityContext
		var ok bool
		prevReq, promptID, cCtx, ok = resolveClaudeContinuityTags(ctx, auth, incomingHeaders, payload, confirmedClaudeCode, existingPrevReq, existingPromptID)
		if ok {
			if continuityCtx := helps.ClaudeContinuityContextFromContext(ctx); continuityCtx != nil {
				*continuityCtx = cCtx
			}
		}
	}

	now := claudeCodeCurrentTime(cfg, auth)
	if dateGeneratedAt != nil {
		*dateGeneratedAt = now
	}
	payload = checkSystemInstructionsWithSigningModeAt(
		ctx,
		payload,
		settings.strictMode,
		cchSigning,
		billingVersion,
		"cli",
		workload,
		now,
		isSubagent,
		prevReq,
		promptID,
		!policy.OAuth,
	)

	// In native Claude Code 2.1.258, claude-fable-5-1 requests carry:
	// "fallbacks": [{"model": "claude-opus-5"}]
	model := strings.ToLower(strings.TrimSpace(gjson.GetBytes(payload, "model").String()))
	if isClaudeFable51Model(model) && !isProbeOrHelper {
		if !gjson.GetBytes(payload, "fallbacks").Exists() {
			payload, _ = sjson.SetRawBytes(payload, "fallbacks", []byte(`[{"model":"claude-opus-5"}]`))
		}
		if gjson.GetBytes(payload, "thinking").Exists() {
			thinkingType := gjson.GetBytes(payload, "thinking.type").String()
			if thinkingType == "adaptive" && !gjson.GetBytes(payload, "thinking.display").Exists() {
				payload, _ = sjson.SetBytes(payload, "thinking.display", "updates")
			}
		}
	}

	// Probes never use 1h cache in native Claude Code; ensure any caller-supplied
	// 1h ttl is stripped to match extended-cache-ttl beta suppression. Subagents
	// preserve caller-requested 1h cache TTL (e.g. subagentPromptCacheTtl: 1h).
	if isProbeOrHelper || (isSubagent && !helps.ClaudeSubagentRequests1h(incomingHeaders, payload)) {
		payload = stripClaudeCacheControlTTL(payload)
	}

	// Claude-Code-CLI fingerprint identity (real OAuth or fingerprint-profile=claude-code-cli)
	// is applied later through the shared ApplyClaudeCredentialMetadata path.
	// Other non-OAuth cloaking keeps the legacy per-request fake user_id.
	if !policy.ProfileClaudeCodeCLI {
		var errFakeUserID error
		payload, errFakeUserID = injectFakeUserID(ctx, payload, apiKey, settings.cacheUserID)
		if errFakeUserID != nil {
			return nil, false, errFakeUserID
		}
	}

	// Apply sensitive word obfuscation
	if obfuscateSensitiveWords && len(settings.sensitiveWords) > 0 {
		matcher := helps.BuildSensitiveWordMatcher(settings.sensitiveWords)
		payload = helps.ObfuscateSensitiveWords(payload, matcher)
	}

	return payload, true, nil
}

type claudeCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// claudeCodeCacheControl is the default Claude Code breakpoint shape.
//
// Recovered from the cache-control constructor in the installed 2.1.220,
// 2.1.221 and 2.1.227 binaries, which is byte-identical in all three:
//
//	function ctor({scope, ttl} = {}) {
//	  return {type: "ephemeral", ...ttl && {ttl}, ...scope === "global" && {scope}}
//	}
//
// ttl is spread in only when the caller passes one, so the default native wire
// shape carries no ttl at all. upgradeClaudeCacheControlTTL applies the 1h pool
// separately, for the credentials native selects it on. The struct field order
// preserves the native {type, ttl} key order when sjson marshals a value.
var claudeCodeCacheControl = claudeCacheControl{
	Type: "ephemeral",
}

// claudeCacheControlTTL1h is the only non-default ttl native ever selects.
const claudeCacheControlTTL1h = "1h"

// ensureCacheControl injects default cache_control breakpoints for translated
// entrypoints (Responses/Chat) after cloaking. Placement follows the
// native request builder recovered from the installed binaries:
//  1. LAST system block when no system marker exists
//  2. LAST cacheable message when that message has no marker
//
// Tools are normally not stamped: the native Messages builder never passes a
// cacheControl to its tool-schema converter, and a system breakpoint already
// covers the tools prefix. The one exception is a payload with tools but no
// system at all, which native never produces (it always sends a system prompt).
// Without the fallback such a request has its only breakpoint on the volatile
// final message, so a stateless caller with large tool definitions rewrites the
// whole prefix on every request and never reads it back.
//
// Each section injects independently so cloaking's first-user marker cannot
// suppress system/latest-user breakpoints. Callers still run enforceCacheControlLimit.
// See: https://docs.anthropic.com/en/docs/build-with-claude/prompt-caching
func ensureCacheControl(payload []byte) []byte {
	var materializedInMessages bool
	payload, materializedInMessages = materializeTopLevelCacheControl(payload)
	if !claudePayloadHasCacheableSystem(payload) {
		payload = injectToolsCacheControl(payload)
	}
	payload = injectSystemCacheControl(payload)
	if !materializedInMessages {
		payload = injectMessagesCacheControl(payload)
	}
	return payload
}

func isValidTopClaudeCacheControl(cc gjson.Result) bool {
	return cc.IsObject() && cc.Get("type").String() == "ephemeral"
}

// materializeTopLevelCacheControl makes automatic caching participate in the
// existing breakpoint and TTL rules without changing native passthrough policy.
func materializeTopLevelCacheControl(payload []byte) ([]byte, bool) {
	top := gjson.GetBytes(payload, "cache_control")
	if !isValidTopClaudeCacheControl(top) {
		return payload, false
	}
	apply := func(blockPath string, inMessages bool) ([]byte, bool) {
		existing := gjson.GetBytes(payload, blockPath+".cache_control")
		updated := payload
		if !isValidTopClaudeCacheControl(existing) || (len(existing.Map()) == 1 && len(top.Map()) > 1) {
			var errSet error
			updated, errSet = sjson.SetRawBytes(payload, blockPath+".cache_control", []byte(top.Raw))
			if errSet != nil {
				return payload, false
			}
		}
		result, errDelete := sjson.DeleteBytes(updated, "cache_control")
		if errDelete != nil {
			return payload, false
		}
		return result, inMessages
	}
	applyString := func(path, text string, inMessages bool) ([]byte, bool) {
		block := []byte(buildTextBlock(text, nil))
		block, errSet := sjson.SetRawBytes(block, "cache_control", []byte(top.Raw))
		if errSet != nil {
			return payload, false
		}
		updated, errSet := sjson.SetRawBytes(payload, path, append(append([]byte("["), block...), ']'))
		if errSet != nil {
			return payload, false
		}
		result, errDelete := sjson.DeleteBytes(updated, "cache_control")
		if errDelete != nil {
			return payload, false
		}
		return result, inMessages
	}
	messages := gjson.GetBytes(payload, "messages").Array()
	last := -1
	for i, message := range messages {
		role := message.Get("role").String()
		if (role == "user" || role == "assistant") && claudeMessageEligibleForRollingCache(message) {
			last = i
		}
	}
	if last >= 0 {
		final := messages[len(messages)-1]
		content := final.Get("content")
		if final.Get("role").String() == "system" && content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
			return applyString(fmt.Sprintf("messages.%d.content", len(messages)-1), content.String(), true)
		}
		content = messages[last].Get("content")
		if content.IsArray() {
			if index := lastCacheableClaudeMessageContentBlockIndex(messages[last]); index >= 0 {
				return apply(fmt.Sprintf("messages.%d.content.%d", last, index), true)
			}
		} else if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
			return applyString(fmt.Sprintf("messages.%d.content", last), content.String(), true)
		}
	}
	system := gjson.GetBytes(payload, "system")
	if index := lastCacheableClaudeSystemIndex(system); index >= 0 {
		return apply(fmt.Sprintf("system.%d", index), false)
	}
	if system.Type == gjson.String && strings.TrimSpace(system.String()) != "" {
		return applyString("system", system.String(), false)
	}
	tools := gjson.GetBytes(payload, "tools").Array()
	for i := len(tools) - 1; i >= 0; i-- {
		if !tools[i].Get("defer_loading").Bool() {
			return apply(fmt.Sprintf("tools.%d", i), false)
		}
	}
	return payload, false
}

func claudeCacheControlPath(path string) string {
	if path == "" {
		return "cache_control"
	}
	return path + ".cache_control"
}

// claudePayloadHasCacheableSystem reports whether the payload has a system prompt
// that injectSystemCacheControl can actually host a breakpoint on. An absent key, an
// empty array, an array of only empty/whitespace text blocks, and an empty string
// all leave the tools prefix uncovered.
func claudePayloadHasCacheableSystem(payload []byte) bool {
	system := gjson.GetBytes(payload, "system")
	switch {
	case !system.Exists():
		return false
	case system.IsArray():
		return lastCacheableClaudeSystemIndex(system) >= 0
	case system.Type == gjson.String:
		return strings.TrimSpace(system.String()) != ""
	default:
		return false
	}
}

func claudeSystemBlockCanHostCacheControl(item gjson.Result) bool {
	if !item.IsObject() {
		return false
	}
	if typ := item.Get("type").String(); typ != "" && typ != "text" {
		return false
	}
	return strings.TrimSpace(item.Get("text").String()) != ""
}

func lastCacheableClaudeSystemIndex(system gjson.Result) int {
	if !system.IsArray() {
		return -1
	}
	lastEligible := -1
	system.ForEach(func(index, item gjson.Result) bool {
		if claudeSystemBlockCanHostCacheControl(item) {
			lastEligible = int(index.Int())
		}
		return true
	})
	return lastEligible
}

// upgradeClaudeCacheControlTTL mirrors the native ttl upgrade helper, which only
// touches blocks that already carry a cache_control without a ttl:
//
//	function upgrade(block, ttl) {
//	  if (!("cache_control" in block) || !block.cache_control || block.cache_control.ttl) return block
//	  return {...block, cache_control: {...block.cache_control, ttl}}
//	}
//
// It never creates a breakpoint, so placement stays owned by ensureCacheControl.
// Native gates the 1h selection on OAuth scopes, a non-overage account and an
// allowlisted internal query source, and pushes extended-cache-ttl-2025-04-11
// only when that selection produced a 1h body ttl. CPA has no query-source
// equivalent, so the credential check is the reproducible half: OAuth is exactly
// when claudeCodeCLIBetas emits extended-cache-ttl, which keeps body ttl and the
// beta strictly paired the way native does. API-key credentials keep the plain
// {"type":"ephemeral"} native default, which also avoids sending ttl to
// Anthropic-compatible gateways that never advertised support for it.
func upgradeClaudeCacheControlTTL(payload []byte, ttl string) []byte {
	if ttl == "" || len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}

	upgrade := func(path string, block gjson.Result) {
		cacheControl := block.Get("cache_control")
		if !cacheControl.IsObject() || cacheControl.Get("ttl").Exists() {
			return
		}
		blockType := cacheControl.Get("type")
		if blockType.Type != gjson.String {
			return
		}
		// Rebuild the object so the native {type, ttl, scope} key order survives
		// instead of appending ttl after a caller-supplied scope.
		upgraded := `{"type":` + marshalJSONStringWithoutHTMLEscape(blockType.String()) +
			`,"ttl":` + marshalJSONStringWithoutHTMLEscape(ttl)
		if scope := cacheControl.Get("scope"); scope.Exists() {
			upgraded += `,"scope":` + scope.Raw
		}
		upgraded += "}"
		updated, errSet := sjson.SetRawBytes(payload, claudeCacheControlPath(path), []byte(upgraded))
		if errSet != nil {
			return
		}
		payload = updated
	}

	forEachClaudeCacheControlBlock(payload, upgrade)
	return payload
}

// stripClaudeCacheControlTTL removes any ttl field from cache_control blocks in payload,
// downgrading {"type":"ephemeral","ttl":"..."} to {"type":"ephemeral"}.
// This ensures that when extended-cache-ttl-2025-04-11 is stripped (e.g. on probes,
// subagents, or non-OAuth credentials), the body does not retain a ttl field that would
// trigger Anthropic 400 errors or fingerprint mismatch.
func stripClaudeCacheControlTTL(payload []byte) []byte {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}

	strip := func(path string, block gjson.Result) {
		cacheControl := block.Get("cache_control")
		if !cacheControl.IsObject() || !cacheControl.Get("ttl").Exists() {
			return
		}
		updated, errDel := sjson.DeleteBytes(payload, claudeCacheControlPath(path)+".ttl")
		if errDel != nil {
			return
		}
		payload = updated
	}

	forEachClaudeCacheControlBlock(payload, strip)
	return payload
}

// forEachClaudeCacheControlBlock walks every block that can carry cache_control
// in Anthropic's evaluation order: tools, then system, then messages.
func forEachClaudeCacheControlBlock(payload []byte, visit func(path string, block gjson.Result)) {
	helps.WalkClaudeCacheBlocks(payload, func(path, _ string, block gjson.Result) { visit(path, block) })
}

func callerClaudeSingleUserTurn(payload []byte) bool {
	messages := gjson.GetBytes(payload, "messages")
	return messages.Get("#").Int() == 1 && messages.Get("0.role").String() == "user"
}

// stripClaudeCacheControls removes breakpoints inserted by the proxy's wire profile.
func stripClaudeCacheControls(payload []byte) []byte {
	forEachClaudeCacheControlBlock(payload, func(path string, block gjson.Result) {
		if block.Get("cache_control").Exists() {
			payload, _ = sjson.DeleteBytes(payload, claudeCacheControlPath(path))
		}
	})
	return payload
}

func shouldEnsureCacheControl(payload []byte, cloaked, confirmedClaudeCode bool) bool {
	return !confirmedClaudeCode && (cloaked || countCacheControls(payload) == 0)
}

// claudeCallerUsesOnlyShortCache checks the caller's translated breakpoints
// before system relocation or the four-breakpoint limit can remove them.
func claudeCallerUsesOnlyShortCache(body []byte) bool {
	if !bytes.Contains(body, []byte("5m")) && !bytes.Contains(body, []byte(`\u`)) {
		return false
	}
	var short, long bool
	forEachClaudeCacheControlBlock(body, func(_ string, block gjson.Result) {
		cc := block.Get("cache_control")
		if !isValidTopClaudeCacheControl(cc) {
			return
		}
		switch cc.Get("ttl").String() {
		case "5m":
			short = true
		case "1h":
			long = true
		}
	})
	return short && !long
}

func prepareClaudeCacheControlForUpstream(body, callerBody []byte, incomingHeaders http.Header, ownsCacheControl, profileCLI, isProbeOrHelper bool) []byte {
	if ownsCacheControl {
		body = ensureCacheControl(body)
	}
	body = enforceCacheControlLimit(body, 4)

	// A CLI profile that owns placement uses the 1h pool for unqualified
	// breakpoints. Probes and subagents without an explicit 1h opt-in use 5m.
	isSubagent := helps.IsClaudeSubagentRequest(incomingHeaders, body)
	subagent1h := isSubagent && helps.ClaudeSubagentRequests1h(incomingHeaders, body)
	if ownsCacheControl && profileCLI && (!isSubagent || subagent1h) && !isProbeOrHelper && !claudeCallerUsesOnlyShortCache(callerBody) {
		body = upgradeClaudeCacheControlTTL(body, claudeCacheControlTTL1h)
	} else if isProbeOrHelper || (isSubagent && !subagent1h) {
		body = stripClaudeCacheControlTTL(body)
	}
	return normalizeCacheControlTTL(body)
}

func countCacheControls(payload []byte) int {
	count := 0

	// Check system
	system := gjson.GetBytes(payload, "system")
	if system.IsArray() {
		system.ForEach(func(_, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				count++
			}
			return true
		})
	}

	// Check tools
	tools := gjson.GetBytes(payload, "tools")
	if tools.IsArray() {
		tools.ForEach(func(_, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				count++
			}
			return true
		})
	}

	// Check messages
	messages := gjson.GetBytes(payload, "messages")
	if messages.IsArray() {
		messages.ForEach(func(_, msg gjson.Result) bool {
			content := msg.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, item gjson.Result) bool {
					if item.Get("cache_control").IsObject() {
						count++
					}
					return true
				})
			}
			return true
		})
	}

	if isValidTopClaudeCacheControl(gjson.GetBytes(payload, "cache_control")) {
		count++
	}

	return count
}

// normalizeCacheControlTTL normalizes cache breakpoints in evaluation order.
// The global scope and 1h TTL each require an uninterrupted prefix of the
// same kind. Narrow the later breakpoint without changing the earlier ones.
func normalizeCacheControlTTL(payload []byte) []byte {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}

	seen5m, seenLocal := false, false
	forEachClaudeCacheControlBlock(payload, func(path string, block gjson.Result) {
		cc := block.Get("cache_control")
		if !cc.IsObject() || cc.Get("type").String() != "ephemeral" {
			return
		}
		if cc.Get("scope").String() != "global" {
			seenLocal = true
		} else if seenLocal {
			if updated, err := sjson.DeleteBytes(payload, claudeCacheControlPath(path)+".scope"); err == nil {
				payload = updated
			}
		}
		if cc.Get("ttl").String() != "1h" {
			seen5m = true
		} else if seen5m {
			if updated, err := sjson.DeleteBytes(payload, claudeCacheControlPath(path)+".ttl"); err == nil {
				payload = updated
			}
		}
	})
	return payload
}

// enforceCacheControlLimit removes excess cache_control blocks from a payload
// so the total does not exceed the Anthropic API limit (currently 4).
//
// Anthropic evaluates cache breakpoints in order: tools → system → messages.
// The most valuable breakpoints are:
//  1. Last tool         — caches ALL tool definitions
//  2. Last system block — caches ALL system content
//  3. Recent messages   — cache conversation context
//
// Removal priority (strip lowest-value first):
//
//	Phase 1: system blocks earliest-first, preserving the last one.
//	Phase 2: tool blocks earliest-first, preserving the last one.
//	Phase 3: message content blocks earliest-first.
//	Phase 4: remaining system blocks (last system).
//	Phase 5: remaining tool blocks (last tool).
func enforceCacheControlLimit(payload []byte, maxBlocks int) []byte {
	if len(payload) == 0 || !gjson.ValidBytes(payload) {
		return payload
	}

	thread := gjson.GetBytes(payload, "thread")
	if thread.Exists() && thread.Type != gjson.Null && maxBlocks > 0 {
		// Anthropic reserves one cache breakpoint for thread continuation.
		maxBlocks--
	}

	total := countCacheControls(payload)
	if total <= maxBlocks {
		return payload
	}

	excess := total - maxBlocks

	system := gjson.GetBytes(payload, "system")
	if system.IsArray() {
		lastIdx := -1
		system.ForEach(func(idx, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				lastIdx = int(idx.Int())
			}
			return true
		})
		if lastIdx >= 0 {
			system.ForEach(func(idx, item gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				i := int(idx.Int())
				if i == lastIdx {
					return true
				}
				if !item.Get("cache_control").IsObject() {
					return true
				}
				path := fmt.Sprintf("system.%d.cache_control", i)
				updated, errDel := sjson.DeleteBytes(payload, path)
				if errDel != nil {
					return true
				}
				payload = updated
				excess--
				return true
			})
		}
	}
	if excess <= 0 {
		return payload
	}

	tools := gjson.GetBytes(payload, "tools")
	if tools.IsArray() {
		lastIdx := -1
		tools.ForEach(func(idx, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				lastIdx = int(idx.Int())
			}
			return true
		})
		if lastIdx >= 0 {
			tools.ForEach(func(idx, item gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				i := int(idx.Int())
				if i == lastIdx {
					return true
				}
				if !item.Get("cache_control").IsObject() {
					return true
				}
				path := fmt.Sprintf("tools.%d.cache_control", i)
				updated, errDel := sjson.DeleteBytes(payload, path)
				if errDel != nil {
					return true
				}
				payload = updated
				excess--
				return true
			})
		}
	}
	if excess <= 0 {
		return payload
	}

	messages := gjson.GetBytes(payload, "messages")
	if messages.IsArray() {
		messages.ForEach(func(msgIdx, msg gjson.Result) bool {
			if excess <= 0 {
				return false
			}
			content := msg.Get("content")
			if !content.IsArray() {
				return true
			}
			content.ForEach(func(itemIdx, item gjson.Result) bool {
				if excess <= 0 {
					return false
				}
				if !item.Get("cache_control").IsObject() {
					return true
				}
				path := fmt.Sprintf("messages.%d.content.%d.cache_control", int(msgIdx.Int()), int(itemIdx.Int()))
				updated, errDel := sjson.DeleteBytes(payload, path)
				if errDel != nil {
					return true
				}
				payload = updated
				excess--
				return true
			})
			return true
		})
	}
	if excess <= 0 {
		return payload
	}

	system = gjson.GetBytes(payload, "system")
	if system.IsArray() {
		system.ForEach(func(idx, item gjson.Result) bool {
			if excess <= 0 {
				return false
			}
			if !item.Get("cache_control").IsObject() {
				return true
			}
			path := fmt.Sprintf("system.%d.cache_control", int(idx.Int()))
			updated, errDel := sjson.DeleteBytes(payload, path)
			if errDel != nil {
				return true
			}
			payload = updated
			excess--
			return true
		})
	}
	if excess <= 0 {
		return payload
	}

	tools = gjson.GetBytes(payload, "tools")
	if tools.IsArray() {
		tools.ForEach(func(idx, item gjson.Result) bool {
			if excess <= 0 {
				return false
			}
			if !item.Get("cache_control").IsObject() {
				return true
			}
			path := fmt.Sprintf("tools.%d.cache_control", int(idx.Int()))
			updated, errDel := sjson.DeleteBytes(payload, path)
			if errDel != nil {
				return true
			}
			payload = updated
			excess--
			return true
		})
	}

	if excess > 0 && isValidTopClaudeCacheControl(gjson.GetBytes(payload, "cache_control")) {
		if updated, errDelete := sjson.DeleteBytes(payload, "cache_control"); errDelete == nil {
			payload = updated
		}
	}

	return payload
}

// injectMessagesCacheControl adds cache_control to the message the native rolling
// breakpoint selector would pick. Recovered from the marker selector in the
// installed 2.1.220/2.1.221/2.1.227 binaries:
//
//	eligible(msg): a non-assistant turn is always eligible; an assistant turn with
//	               string content is eligible; an assistant turn with array content
//	               is eligible only when its last block is not thinking-like.
//	last        := walk back from the end, skipping internal system turns and
//	               ineligible turns.
//	target      := (final turn is a system turn with non-empty STRING content and
//	               last >= 0) ? final turn : last
//
// The final-system special case is deliberately narrow: native requires string
// content there and writes a brand new single text block for it rather than
// stamping the last element of an existing array. Markers on other messages must
// not suppress this rolling write.
func injectMessagesCacheControl(payload []byte) []byte {
	messages := gjson.GetBytes(payload, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return payload
	}

	lastMessageIndex := int(messages.Get("#").Int()) - 1
	lastEligibleIndex := -1
	messages.ForEach(func(index gjson.Result, message gjson.Result) bool {
		if role := message.Get("role").String(); role != "user" && role != "assistant" {
			return true
		}
		if claudeMessageEligibleForRollingCache(message) {
			lastEligibleIndex = int(index.Int())
		}
		return true
	})

	if lastEligibleIndex >= 0 {
		finalMessage := messages.Get(fmt.Sprintf("%d", lastMessageIndex))
		finalContent := finalMessage.Get("content")
		if finalMessage.Get("role").String() == "system" &&
			finalContent.Type == gjson.String &&
			strings.TrimSpace(finalContent.String()) != "" {
			return injectClaudeFinalSystemCacheControl(payload, lastMessageIndex, finalContent.String())
		}
	}
	if lastEligibleIndex < 0 {
		return payload
	}

	contentPath := fmt.Sprintf("messages.%d.content", lastEligibleIndex)
	content := gjson.GetBytes(payload, contentPath)
	if messageContentHasCacheControl(content) {
		return payload
	}

	if content.IsArray() {
		targetBlockIndex := lastCacheableClaudeMessageContentBlockIndex(messages.Get(fmt.Sprintf("%d", lastEligibleIndex)))
		if targetBlockIndex >= 0 {
			cacheControlPath := fmt.Sprintf("messages.%d.content.%d.cache_control", lastEligibleIndex, targetBlockIndex)
			result, err := sjson.SetBytes(payload, cacheControlPath, claudeCodeCacheControl)
			if err != nil {
				log.Warnf("failed to inject cache_control into messages: %v", err)
				return payload
			}
			payload = result
		}
	} else if content.Type == gjson.String && strings.TrimSpace(content.String()) != "" {
		newContent := "[" + buildTextBlock(content.String(), &claudeCodeCacheControl) + "]"
		result, err := sjson.SetRawBytes(payload, contentPath, []byte(newContent))
		if err != nil {
			log.Warnf("failed to inject cache_control into message string content: %v", err)
			return payload
		}
		payload = result
	}

	return payload
}

func isEmptyClaudeTextBlock(block gjson.Result) bool {
	return block.IsObject() &&
		block.Get("type").String() == "text" &&
		strings.TrimSpace(block.Get("text").String()) == ""
}

func claudeContentBlockCanHostCacheControl(block gjson.Result) bool {
	if !block.IsObject() {
		return false
	}
	switch block.Get("type").String() {
	case "", "thinking", "redacted_thinking":
		return false
	case "text":
		return strings.TrimSpace(block.Get("text").String()) != ""
	default:
		return true
	}
}

func lastCacheableClaudeMessageContentBlockIndex(message gjson.Result) int {
	content := message.Get("content")
	if !content.IsArray() {
		return -1
	}
	blocks := content.Array()
	if len(blocks) == 0 {
		return -1
	}
	isAssistant := message.Get("role").String() == "assistant"
	for i := len(blocks) - 1; i >= 0; i-- {
		block := blocks[i]
		if isEmptyClaudeTextBlock(block) {
			continue
		}
		if isAssistant {
			switch block.Get("type").String() {
			case "thinking", "redacted_thinking":
				return -1
			}
		}
		if claudeContentBlockCanHostCacheControl(block) {
			return i
		}
	}
	return -1
}

// claudeMessageEligibleForRollingCache reports whether the native selector would
// consider this user/assistant turn as a rolling breakpoint host. Native rejects
// an assistant turn whose last content block is thinking-like, because a thinking
// block cannot host the marker, and Anthropic rejects cache_control on empty text blocks.
func claudeMessageEligibleForRollingCache(message gjson.Result) bool {
	content := message.Get("content")
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String()) != ""
	}
	return lastCacheableClaudeMessageContentBlockIndex(message) >= 0
}

// injectClaudeFinalSystemCacheControl reproduces the native final-system special
// case, which replaces the string content with a single marked text block.
func injectClaudeFinalSystemCacheControl(payload []byte, messageIndex int, text string) []byte {
	contentPath := fmt.Sprintf("messages.%d.content", messageIndex)
	newContent := "[" + buildTextBlock(text, &claudeCodeCacheControl) + "]"
	result, err := sjson.SetRawBytes(payload, contentPath, []byte(newContent))
	if err != nil {
		log.Warnf("failed to inject cache_control into trailing system message: %v", err)
		return payload
	}
	return result
}

func messageContentHasCacheControl(content gjson.Result) bool {
	if content.IsArray() {
		found := false
		content.ForEach(func(_, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				found = true
				return false
			}
			return true
		})
		return found
	}
	return false
}

// injectToolsCacheControl adds cache_control to the last non-deferred tool in the tools array.
// Deferred tools cannot use prompt caching, so trailing deferred tools are skipped.
// This only adds cache_control if NO tool in the array already has it.
func injectToolsCacheControl(payload []byte) []byte {
	tools := gjson.GetBytes(payload, "tools")
	if !tools.Exists() || !tools.IsArray() {
		return payload
	}

	// Check if ANY tool already has cache_control and find the last eligible tool.
	hasCacheControlInTools := false
	lastEligibleToolIndex := -1
	tools.ForEach(func(index, tool gjson.Result) bool {
		if tool.Get("cache_control").IsObject() {
			hasCacheControlInTools = true
			return false
		}
		if !tool.Get("defer_loading").Bool() {
			lastEligibleToolIndex = int(index.Int())
		}
		return true
	})
	if hasCacheControlInTools || lastEligibleToolIndex < 0 {
		return payload
	}

	lastToolPath := fmt.Sprintf("tools.%d.cache_control", lastEligibleToolIndex)
	result, err := sjson.SetBytes(payload, lastToolPath, claudeCodeCacheControl)
	if err != nil {
		log.Warnf("failed to inject cache_control into tools array: %v", err)
		return payload
	}

	return result
}

// injectSystemCacheControl adds cache_control to the last element in the system prompt.
// Converts string system prompts to array format if needed.
// This only adds cache_control if NO system element already has it.
func injectSystemCacheControl(payload []byte) []byte {
	system := gjson.GetBytes(payload, "system")
	if !system.Exists() {
		return payload
	}

	if system.IsArray() {
		count := int(system.Get("#").Int())
		if count == 0 {
			return payload
		}

		// Check if ANY system element already has cache_control and find the last cacheable element.
		hasCacheControlInSystem := false
		lastEligibleSystemIndex := -1
		system.ForEach(func(index, item gjson.Result) bool {
			if item.Get("cache_control").IsObject() {
				hasCacheControlInSystem = true
				return false
			}
			if claudeSystemBlockCanHostCacheControl(item) {
				lastEligibleSystemIndex = int(index.Int())
			}
			return true
		})
		if hasCacheControlInSystem || lastEligibleSystemIndex < 0 {
			return payload
		}

		// Add cache_control to the last cacheable system element
		lastSystemPath := fmt.Sprintf("system.%d.cache_control", lastEligibleSystemIndex)
		result, err := sjson.SetBytes(payload, lastSystemPath, claudeCodeCacheControl)
		if err != nil {
			log.Warnf("failed to inject cache_control into system array: %v", err)
			return payload
		}
		payload = result
	} else if system.Type == gjson.String {
		// Empty/blank strings are not cacheable hosts. claudePayloadHasCacheableSystem
		// already treats them as missing so tools can cover the prefix; converting them
		// here would create a second, useless breakpoint on whitespace.
		if strings.TrimSpace(system.String()) == "" {
			return payload
		}
		// Convert string system prompt to an ordered native text block.
		newSystem := "[" + buildTextBlock(system.String(), &claudeCodeCacheControl) + "]"
		result, err := sjson.SetRawBytes(payload, "system", []byte(newSystem))
		if err != nil {
			log.Warnf("failed to inject cache_control into system string: %v", err)
			return payload
		}
		payload = result
	}

	return payload
}

func ensureModelMaxTokens(body []byte, modelID string) []byte {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return body
	}

	if maxTokens := gjson.GetBytes(body, "max_tokens"); maxTokens.Exists() {
		return body
	}

	for _, provider := range registry.GetGlobalRegistry().GetModelProviders(strings.TrimSpace(modelID)) {
		if strings.EqualFold(provider, "claude") {
			maxTokens := defaultModelMaxTokens
			if info := registry.GetGlobalRegistry().GetModelInfo(strings.TrimSpace(modelID), "claude"); info != nil && info.MaxCompletionTokens > 0 {
				maxTokens = info.MaxCompletionTokens
			}
			body, _ = sjson.SetBytes(body, "max_tokens", maxTokens)
			return body
		}
	}

	return body
}
