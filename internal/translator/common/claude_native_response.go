package common

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ClaudeThinkingTokens distinguishes a reported zero from a missing or malformed
// counter. Only a valid cumulative value replaces an earlier stream sample.
func ClaudeThinkingTokens(usage gjson.Result) (int64, bool) {
	return ClaudeUsageCounter(usage.Get("output_tokens_details.thinking_tokens"))
}

// ClaudeUsageCounter accepts cumulative token counters, including a real zero.
// Invalid or absent samples must not silently reset earlier observations.
func ClaudeUsageCounter(tokens gjson.Result) (int64, bool) {
	if tokens.Type != gjson.Number {
		return 0, false
	}
	value, err := strconv.ParseInt(tokens.Raw, 10, 64)
	return value, err == nil && value >= 0
}

// ClaudeCacheWrites uses the aggregate when present. A lifetime breakdown
// describes the same writes, not additional tokens to add to the aggregate.
func ClaudeCacheWrites(usage gjson.Result) (int64, bool) {
	if total := usage.Get("cache_creation_input_tokens"); total.Exists() {
		return ClaudeUsageCounter(total)
	}
	split := usage.Get("cache_creation")
	if !split.IsObject() {
		return 0, false
	}
	var total int64
	found := false
	for _, key := range []string{"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"} {
		v := split.Get(key)
		if !v.Exists() {
			continue
		}
		n, ok := ClaudeUsageCounter(v)
		if !ok || n > math.MaxInt64-total {
			return 0, false
		}
		found = true
		total += n
	}
	return total, found
}

// ClaudeMessagesJSONToSSE adapts a native Messages response for the existing SSE
// aggregators and returns its model. SSE and other payloads pass through unchanged.
func ClaudeMessagesJSONToSSE(rawJSON []byte) ([]byte, string) {
	if !gjson.ValidBytes(rawJSON) {
		return rawJSON, ""
	}
	root := gjson.ParseBytes(rawJSON)
	if root.Get("type").String() != "message" || !root.Get("content").IsArray() {
		return rawJSON, ""
	}

	var out bytes.Buffer
	emit := func(event map[string]any) {
		// All values are JSON primitives or validated raw JSON from the response.
		payload, _ := json.Marshal(event)
		out.WriteString("data: ")
		out.Write(payload)
		out.WriteString("\n\n")
	}
	message, _ := sjson.SetRawBytes(rawJSON, "content", []byte(`[]`))
	message, _ = sjson.SetBytes(message, "stop_reason", nil)
	message, _ = sjson.SetBytes(message, "stop_sequence", nil)
	emit(map[string]any{"type": "message_start", "message": json.RawMessage(message)})

	for index, block := range root.Get("content").Array() {
		start := []byte(block.Raw)
		var delta map[string]any
		switch block.Get("type").String() {
		case "text":
			start, _ = sjson.SetBytes(start, "text", "")
			delta = map[string]any{"type": "text_delta", "text": block.Get("text").String()}
		case "tool_use":
			start, _ = sjson.SetRawBytes(start, "input", []byte(`{}`))
			input := block.Get("input").Raw
			if input == "" {
				input = "{}"
			}
			delta = map[string]any{"type": "input_json_delta", "partial_json": input}
		case "thinking":
			start, _ = sjson.SetBytes(start, "thinking", "")
			start, _ = sjson.SetBytes(start, "signature", "")
			delta = map[string]any{"type": "thinking_delta", "thinking": block.Get("thinking").String()}
		}
		emit(map[string]any{"type": "content_block_start", "index": index, "content_block": json.RawMessage(start)})
		if delta != nil {
			emit(map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
		}
		if block.Get("type").String() == "text" {
			for _, citation := range block.Get("citations").Array() {
				emit(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{
					"type": "citations_delta", "citation": json.RawMessage(citation.Raw),
				}})
			}
		}
		if block.Get("type").String() == "thinking" && block.Get("signature").Exists() {
			emit(map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{
				"type": "signature_delta", "signature": block.Get("signature").String(),
			}})
		}
		emit(map[string]any{"type": "content_block_stop", "index": index})
	}
	usage := json.RawMessage(root.Get("usage").Raw)
	if len(usage) == 0 {
		usage = json.RawMessage(`{}`)
	}
	emit(map[string]any{"type": "message_delta", "delta": map[string]any{
		"stop_reason": root.Get("stop_reason").Value(), "stop_sequence": root.Get("stop_sequence").Value(),
	}, "usage": usage})
	emit(map[string]any{"type": "message_stop"})
	return out.Bytes(), root.Get("model").String()
}
