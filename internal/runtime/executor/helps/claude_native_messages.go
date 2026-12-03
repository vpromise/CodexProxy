package helps

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type nativeMessagesInputError string

func (e nativeMessagesInputError) Error() string       { return string(e) }
func (nativeMessagesInputError) StatusCode() int       { return http.StatusBadRequest }
func (nativeMessagesInputError) IsRequestScoped() bool { return true }

// PrepareCustomNativeClaudeMessages applies the documented Messages contract on
// gateways that otherwise accept invalid requests or opt callers into summaries.
// First-party endpoints perform their own validation, including private betas.
func PrepareCustomNativeClaudeMessages(original, body []byte, headers http.Header, attrs map[string]string) ([]byte, error) {
	model := customClaudeModel(gjson.GetBytes(body, "model").String())
	if model == "" {
		return body, nil
	}
	if err := validateCustomClaudeBetas(headers, attrs); err != nil {
		return nil, err
	}
	if !gjson.GetBytes(original, "max_tokens").Exists() || !gjson.GetBytes(body, "max_tokens").Exists() {
		return nil, nativeMessagesInputError("max_tokens: Field required")
	}
	for i, message := range gjson.GetBytes(body, "messages").Array() {
		if message.Get("role").String() != "assistant" || !message.Get("content").IsArray() {
			continue
		}
		for j, block := range message.Get("content").Array() {
			if block.Get("type").String() != "thinking" {
				continue
			}
			signature := block.Get("signature")
			switch {
			case !signature.Exists():
				return nil, nativeMessagesInputError(fmt.Sprintf("messages.%d.content.%d.thinking.signature: Field required", i, j))
			case signature.Type == gjson.String && signature.Str == "":
				return nil, nativeMessagesInputError(fmt.Sprintf("messages.%d.content.%d: Invalid `signature` in `thinking` block", i, j))
			}
			// Non-empty signatures are opaque. Only the issuer can verify them.
		}
	}

	thinking := gjson.GetBytes(body, "thinking")
	if err := validateCustomClaudeThinkingBudget(model, thinking); err != nil {
		return nil, err
	}
	if thinking.Get("display").Exists() {
		return body, nil
	}
	kind := thinking.Get("type").String()
	if onByDefault, known := customClaudeAdaptiveModelDefaults[model]; known {
		if onByDefault && !thinking.Exists() {
			return sjson.SetRawBytes(body, "thinking", []byte(`{"type":"adaptive","display":"omitted"}`))
		}
		if kind == "adaptive" {
			return sjson.SetBytes(body, "thinking.display", "omitted")
		}
		return body, nil
	}
	// These models default to summarized only when thinking is enabled.
	// https://platform.claude.com/docs/en/build-with-claude/thinking#controlling-thinking-display
	if (model == "claude-haiku-4-5" && kind == "enabled") || (model == "claude-sonnet-4-6" && (kind == "enabled" || kind == "adaptive")) {
		return sjson.SetBytes(body, "thinking.display", "summarized")
	}
	return body, nil
}

// ValidateCustomClaudeTokenCount checks caller controls before local estimation.
// Counting accepts requests without max_tokens and does not emit generation defaults.
func ValidateCustomClaudeTokenCount(upstreamModel string, body []byte, headers http.Header, attrs map[string]string) error {
	model := customClaudeModel(upstreamModel)
	if model == "" {
		return nil
	}
	if err := validateCustomClaudeBetas(headers, attrs); err != nil {
		return err
	}
	return validateCustomClaudeThinkingBudget(model, gjson.GetBytes(body, "thinking"))
}

// Accept dated pins and provider-prefixed model IDs without matching arbitrary deployments.
func customClaudeModel(id string) string {
	model := strings.TrimPrefix(id, "anthropic/")
	if !strings.HasPrefix(model, "claude-") {
		return ""
	}
	if dash := strings.LastIndexByte(model, '-'); dash >= 0 {
		if _, err := time.Parse("20060102", model[dash+1:]); err == nil {
			model = model[:dash]
		}
	}
	// OpenRouter also publishes dated Anthropic 4.x IDs with the version
	// before the family, for example anthropic/claude-4.7-opus-20260416.
	if strings.HasPrefix(id, "anthropic/") {
		version, family, ok := strings.Cut(strings.TrimPrefix(model, "claude-"), "-")
		if ok && slices.Contains([]string{"haiku", "sonnet", "opus"}, family) && slices.Contains([]string{"4.5", "4.6", "4.7", "4.8"}, version) {
			model = "claude-" + family + "-" + version
		}
	}
	return strings.ReplaceAll(model, ".", "-")
}

// These models reject manual extended thinking and default to omitted display
// in adaptive mode. The value specifies whether thinking is on by default.
var customClaudeAdaptiveModelDefaults = map[string]bool{
	"claude-opus-4-7":   false,
	"claude-opus-4-8":   false,
	"claude-sonnet-5":   true,
	"claude-opus-5":     true,
	"claude-fable-5":    true,
	"claude-fable-5-1":  true,
	"claude-fable-5-2":  true,
	"claude-haiku-5-5":  true,
	"claude-sonnet-5-5": true,
	"claude-opus-5-5":   true,
}

func validateCustomClaudeThinkingBudget(model string, thinking gjson.Result) error {
	if thinking.Get("type").String() != "enabled" {
		return nil
	}
	if _, known := customClaudeAdaptiveModelDefaults[model]; known {
		// https://platform.claude.com/docs/en/build-with-claude/thinking-troubleshooting
		return nativeMessagesInputError(`"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`)
	}
	budget := thinking.Get("budget_tokens")
	if budget.Type == gjson.Number && budget.Num < 1024 {
		return nativeMessagesInputError("thinking.enabled.budget_tokens: Input should be greater than or equal to 1024")
	}
	return nil
}

// Public flags from AnthropicBetaParam, plus the native flags supported by this
// executor. Credential-level headers can opt a custom channel into a private
// or newer beta before this snapshot is updated.
// https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/types/anthropic_beta_param.py
var customClaudePublicBetas = func() map[string]bool {
	values := strings.Fields(`admin-user-sign-out-2026-10-08
advanced-tool-use-2025-11-20
advisor-tool-2026-03-01
afk-mode-2026-01-31
agent-memory-2026-07-22
analytics-usage-cost-2026-08-24
cache-diagnosis-2026-04-07
ce-claude-code-managed-settings-2026-10-06
ce-plugins-2026-09-01
ce-user-management-2026-07-13
claude-code-20250219
code-execution-2025-05-22
compact-2026-01-12
compact-2026-09-04
computer-use-2024-10-22
computer-use-2025-01-24
computer-use-2025-11-24
context-1m-2025-08-07
context-management-2025-06-27
dangerous-tool-use-2026-09-03
dev-full-thinking-2025-05-14
dreaming-2026-04-21
effort-2025-11-24
efs-2026-10-01
experimental-claude-tag-2026-10-21
extended-cache-ttl-2025-04-11
fallback-credit-2026-06-01
fallback-credit-2026-07-01
fast-mode-2026-02-01
files-api-2025-04-14
google-managed-data-controls-2026-09-01
inline-tools-2026-09-15
interleaved-thinking-2025-05-14
managed-agents-2026-04-01
mcp-client-2025-04-04
mcp-client-2025-11-20
mcp-client-2026-09-15
mcp-tunnels-2026-06-22
message-batches-2024-09-24
message-threads-2026-08-12
mid-conversation-output-config-2026-07-01
mid-conversation-system-2026-04-07
mid-conversation-system-clear-at-2026-08-21
mid-conversation-tool-changes-2026-07-01
model-context-window-exceeded-2025-08-26
oauth-2025-04-20
output-128k-2025-02-19
output-300k-2026-03-24
pdfs-2024-09-25
per-turn-control-2026-07-01
prompt-caching-2024-07-31
prompt-caching-evict-2026-05-12
prompt-caching-scope-2026-01-05
redact-thinking-2026-02-12
server-side-fallback-2026-06-01
server-side-fallback-2026-07-01
skills-2025-10-02
spend-limit-reads-2026-09-26
structured-outputs-2025-11-13
structured-outputs-2025-12-15
task-budgets-2026-03-13
telemetry-destinations-2026-08-11
thinking-binding-controls-2026-08-01
thinking-display-updates-2026-08-18
thinking-resumption-2026-07-17
thinking-token-count-2026-05-13
timing-2026-09-09
token-counting-2024-11-01
token-efficient-tools-2025-02-19
user-profiles-2026-03-24
user-profiles-2026-08-18
user-profiles-2026-09-04
user-profiles-billing-2026-10-01
webhooks-2026-10-07`)
	known := make(map[string]bool, len(values))
	for _, name := range values {
		known[name] = true
	}
	return known
}()

func validateCustomClaudeBetas(headers http.Header, attrs map[string]string) error {
	lines := HeaderValuesCaseInsensitive(headers, "Anthropic-Beta")
	if len(lines) == 0 {
		return nil
	}
	var configured []string
	for key, value := range attrs {
		if strings.EqualFold(key, "header:anthropic-beta") {
			for _, name := range strings.Split(value, ",") {
				configured = append(configured, strings.TrimSpace(name))
			}
		}
	}
	var unknown []string
	for _, line := range lines {
		for _, name := range strings.Split(line, ",") {
			name = strings.TrimSpace(name)
			if name != "" && !customClaudePublicBetas[name] && !slices.Contains(configured, name) && !slices.Contains(unknown, name) {
				unknown = append(unknown, name)
			}
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	// https://platform.claude.com/docs/en/api/beta-headers#error-handling
	return nativeMessagesInputError(fmt.Sprintf("Unexpected value(s) `%s` for the `anthropic-beta` header. Please consult our documentation at platform.claude.com/docs or try again without the header.", strings.Join(unknown, ", ")))
}

// ClaudeErrorContainsRequestCredential checks decoded JSON strings, including
// object keys, before passing a custom upstream's diagnostic envelope through.
func ClaudeErrorContainsRequestCredential(body []byte, requestID string, headers http.Header) bool {
	var credentials []string
	for name, values := range headers {
		for _, value := range values {
			if value == "" || util.MaskSensitiveHeaderValue(name, value) == value {
				continue
			}
			if strings.Contains(strings.ToLower(name), "authorization") {
				if _, token, ok := strings.Cut(value, " "); ok {
					value = strings.TrimSpace(token)
				}
			}
			if value != "" {
				if strings.Contains(requestID, value) {
					return true
				}
				credentials = append(credentials, value)
			}
		}
	}
	if len(credentials) == 0 {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if value, ok := token.(string); ok {
			for _, secret := range credentials {
				if strings.Contains(value, secret) {
					return true
				}
			}
		}
	}
}
