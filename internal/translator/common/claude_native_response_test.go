package common_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	chat "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/claude/openai/chat-completions"
	responses "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/claude/openai/responses"
	"github.com/tidwall/gjson"
)

func TestClaudeNativeResponseNonStreamModelAndContent(t *testing.T) {
	text := "line 1\n\"quoted\" \\ 雪 <tag>"
	input := map[string]any{"nested": map[string]any{"text": text, "items": []any{true, nil, float64(2)}}, "empty": map[string]any{}}
	raw, errMarshal := json.Marshal(map[string]any{
		"id": "msg_native", "type": "message", "role": "assistant", "model": "claude-native",
		"content": []any{
			map[string]any{"type": "thinking", "thinking": text, "signature": "sig\n\"native"},
			map[string]any{"type": "redacted_thinking", "data": "opaque-data"},
			map[string]any{"type": "text", "text": text},
			map[string]any{"type": "tool_use", "id": "tool_native", "name": "lookup", "input": input},
		},
		"stop_reason": "tool_use", "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 11, "output_tokens": 9},
	})
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	for _, provider := range []struct {
		name      string
		convert   func(context.Context, string, []byte, []byte, []byte, *any) []byte
		textPath  string
		thinkPath string
		argsPath  string
	}{
		{"chat", chat.ConvertClaudeResponseToOpenAINonStream, "choices.0.message.content", "choices.0.message.reasoning_content", "choices.0.message.tool_calls.0.function.arguments"},
		{"responses", responses.ConvertClaudeResponseToOpenAIResponsesNonStream, "output.2.content.0.text", "output.0.summary.0.text", "output.3.arguments"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			for _, request := range []string{`{}`, `{"model":"request-alias"}`} {
				t.Run(request, func(t *testing.T) {
					out := provider.convert(context.Background(), "executor-alias", []byte(request), []byte(request), raw, nil)
					root := gjson.ParseBytes(out)
					for path, want := range map[string]string{"model": "claude-native", "id": "msg_native", provider.textPath: text, provider.thinkPath: text} {
						if got := root.Get(path).String(); got != want {
							t.Errorf("%s = %q, want %q", path, got, want)
						}
					}
					var gotInput map[string]any
					if errUnmarshal := json.Unmarshal([]byte(root.Get(provider.argsPath).String()), &gotInput); errUnmarshal != nil {
						t.Errorf("invalid tool arguments: %v", errUnmarshal)
					} else if !reflect.DeepEqual(gotInput, input) {
						t.Errorf("tool arguments = %#v, want %#v", gotInput, input)
					}
					if provider.name == "responses" {
						for path, want := range map[string]string{
							"output.0.type": "reasoning", "output.0.encrypted_content": "sig\n\"native",
							"output.1.type": "reasoning", "output.1.encrypted_content": responses.ClaudeResponsesRedactedThinkingPrefix + "opaque-data",
							"output.3.call_id": "tool_native", "output.3.name": "lookup",
						} {
							if got := root.Get(path).String(); got != want {
								t.Errorf("%s = %q, want %q", path, got, want)
							}
						}
					}
				})
			}
		})
	}
}

func TestClaudeConvertedCacheUsage(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"id":"msg_cache","usage":{"input_tokens":2,"cache_read_input_tokens":1397,"cache_creation":{"ephemeral_5m_input_tokens":120,"ephemeral_1h_input_tokens":36}}}}`
	for _, tc := range []struct {
		name, delta string
		input, read int64
	}{
		{"split only", "", 1555, 1397},
		{"invalid delta", `,"cache_read_input_tokens":null,"cache_creation_input_tokens":-1`, 1555, 1397},
		{"zero", `,"cache_read_input_tokens":0,"cache_creation_input_tokens":0`, 2, 0},
		{"total wins", `,"cache_creation_input_tokens":156,"cache_creation":{"ephemeral_5m_input_tokens":120}`, 1555, 1397},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(start + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9` + tc.delta + `}}` + "\n" + `data: {"type":"message_stop"}`)
			a := chat.ConvertClaudeResponseToOpenAINonStream(t.Context(), "", nil, nil, data, nil)
			b := responses.ConvertClaudeResponseToOpenAIResponsesNonStream(t.Context(), "", nil, nil, data, nil)
			for key, raw := range map[string][]byte{"prompt_tokens": a, "input_tokens": b} {
				u := gjson.GetBytes(raw, "usage")
				if u.Get(key).Int() != tc.input || u.Get(key+"_details.cached_tokens").Int() != tc.read || u.Get("total_tokens").Int() != tc.input+9 {
					t.Errorf("%s: %s", key, u.Raw)
				}
			}
		})
	}
}
