package thinking

import (
	"github.com/router-for-me/CLIProxyAPI/v7/internal/signature"
	"github.com/tidwall/gjson"
)

// GetThinkingText extracts the thinking text from a content part.
// Handles various formats:
// - Simple string: { "thinking": "text" } or { "text": "text" }
// - Wrapped object: { "thinking": { "text": "text", "cache_control": {...} } }
// - Plain text blocks: { "text": "text" }
// Returns the extracted text string.
func GetThinkingText(part gjson.Result) string {
	return signature.ClaudeThinkingBlockText(part)
}
