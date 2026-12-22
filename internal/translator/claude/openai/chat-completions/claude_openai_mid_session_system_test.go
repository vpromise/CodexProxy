package chat_completions

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestConvertOpenAIRequestToClaude_MidSessionSystemStaysInPlace(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"reminder 1"},
		{"role":"assistant","content":"a1"},
		{"role":"user","content":"q2"},
		{"role":"developer","content":"reminder 2"}
	]}`)
	out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)

	system := gjson.GetBytes(out, "system").Array()
	if len(system) != 1 || system[0].Get("text").String() != "base" {
		t.Fatalf("system = %s, want only base", gjson.GetBytes(out, "system").Raw)
	}
	wantRoles := []string{"user", "system", "assistant", "user", "system"}
	messages := gjson.GetBytes(out, "messages").Array()
	if len(messages) != len(wantRoles) {
		t.Fatalf("message count = %d, want %d. Output: %s", len(messages), len(wantRoles), string(out))
	}
	for i, want := range wantRoles {
		if got := messages[i].Get("role").String(); got != want {
			t.Fatalf("messages[%d].role = %q, want %q", i, got, want)
		}
	}
	if got := messages[1].Get("content.0.text").String(); got != "reminder 1" {
		t.Fatalf("messages[1] text = %q, want reminder 1", got)
	}
	if got := messages[4].Get("content.0.text").String(); got != "reminder 2" {
		t.Fatalf("messages[4] text = %q, want reminder 2", got)
	}
}

func TestConvertOpenAIRequestToClaude_ConsecutiveMidSessionSystemsKeepSeparateTurns(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"s1"},
		{"role":"developer","content":"s2"}
	]}`)
	out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if got := gjson.GetBytes(out, "messages.#.role").Raw; got != `["user","system","system"]` {
		t.Fatalf("messages roles = %s, want [user,system,system]; output=%s", got, string(out))
	}
	if got := gjson.GetBytes(out, "messages.1.content.0.text").String(); got != "s1" {
		t.Fatalf("messages.1 text = %q, want s1", got)
	}
	if got := gjson.GetBytes(out, "messages.2.content.0.text").String(); got != "s2" {
		t.Fatalf("messages.2 text = %q, want s2", got)
	}
}

func TestConvertOpenAIRequestToClaude_AppendOnlyHistoryKeepsTranslatedPrefix(t *testing.T) {
	turn1 := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"}
	]}`)
	turn2 := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"system","content":"budget 100"},
		{"role":"assistant","content":"a1"},
		{"role":"user","content":"q2"},
		{"role":"system","content":"budget 90"}
	]}`)
	out1 := ConvertOpenAIRequestToClaude("claude-opus-5-5", turn1, false)
	out2 := ConvertOpenAIRequestToClaude("claude-opus-5-5", turn2, false)

	if a, b := gjson.GetBytes(out1, "system").Raw, gjson.GetBytes(out2, "system").Raw; a != b {
		t.Fatalf("system changed between turns: %s -> %s", a, b)
	}
	m1 := gjson.GetBytes(out1, "messages").Array()
	m2 := gjson.GetBytes(out2, "messages").Array()
	if len(m2) <= len(m1) {
		t.Fatalf("turn 2 should append messages: len(m1)=%d len(m2)=%d", len(m1), len(m2))
	}
	for i := range m1 {
		if m1[i].Raw != m2[i].Raw {
			t.Fatalf("messages[%d] changed between turns: %s -> %s", i, m1[i].Raw, m2[i].Raw)
		}
	}
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemAfterAssistantWaitsForNextUserOrToolResult(t *testing.T) {
	t.Run("before next user", func(t *testing.T) {
		inputJSON := []byte(`{"messages":[
			{"role":"system","content":"base"},
			{"role":"user","content":"q1"},
			{"role":"assistant","content":"a1"},
			{"role":"developer","content":"mid"},
			{"role":"user","content":"q2"}
		]}`)
		out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
		if got := gjson.GetBytes(out, "messages.#.role").Raw; got != `["user","assistant","user","system"]` {
			t.Fatalf("messages roles = %s, want [user,assistant,user,system]; output=%s", got, string(out))
		}
		if got := gjson.GetBytes(out, "messages.3.content.0.text").String(); got != "mid" {
			t.Fatalf("messages.3 text = %q, want mid", got)
		}
	})

	t.Run("between tool call and tool result", func(t *testing.T) {
		inputJSON := []byte(`{"messages":[
			{"role":"user","content":"q1"},
			{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},
			{"role":"system","content":"mid tool rule"},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}
		]}`)
		out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
		if got := gjson.GetBytes(out, "messages.#.role").Raw; got != `["user","assistant","user","system"]` {
			t.Fatalf("messages roles = %s, want [user,assistant,user,system]; output=%s", got, string(out))
		}
		if got := gjson.GetBytes(out, "messages.2.content.0.type").String(); got != "tool_result" {
			t.Fatalf("messages.2.content.0.type = %q, want tool_result", got)
		}
		if got := gjson.GetBytes(out, "messages.3.content.0.text").String(); got != "mid tool rule" {
			t.Fatalf("messages.3 text = %q, want mid tool rule", got)
		}
	})
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemWithoutFollowingUserStaysTopLevel(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"system","content":"base"},
		{"role":"user","content":"q1"},
		{"role":"assistant","content":"a1"},
		{"role":"system","content":"late"}
	]}`)
	out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	system := gjson.GetBytes(out, "system").Array()
	if len(system) != 2 {
		t.Fatalf("system len = %d, want 2 (base, late). Output: %s", len(system), string(out))
	}
	if got := system[0].Get("text").String(); got != "base" {
		t.Fatalf("system.0.text = %q, want base", got)
	}
	if got := system[1].Get("text").String(); got != "late" {
		t.Fatalf("system.1.text = %q, want late", got)
	}
	for _, m := range gjson.GetBytes(out, "messages").Array() {
		if m.Get("role").String() == "system" {
			t.Fatalf("unexpected role=system turn after assistant. Output: %s", string(out))
		}
	}
}

func TestConvertOpenAIRequestToClaude_LegacyModelHoistsMidSessionSystem(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"user","content":"q1"},
		{"role":"system","content":"reminder"}
	]}`)
	out := ConvertOpenAIRequestToClaude("claude-opus-4-5", inputJSON, false)
	if got := gjson.GetBytes(out, "system.0.text").String(); got != "reminder" {
		t.Fatalf("system.0.text = %q, want reminder. Output: %s", got, string(out))
	}
	for _, m := range gjson.GetBytes(out, "messages").Array() {
		if m.Get("role").String() == "system" {
			t.Fatalf("legacy model must not emit role=system turn. Output: %s", string(out))
		}
	}
}

func TestConvertOpenAIRequestToClaude_MidSessionSystemPreservesCacheControl(t *testing.T) {
	inputJSON := []byte(`{"messages":[
		{"role":"user","content":"q1"},
		{"role":"system","cache_control":{"type":"ephemeral"},"content":[
			{"type":"text","text":"part 1"},
			{"type":"text","text":"   "}
		]}
	]}`)
	out := ConvertOpenAIRequestToClaude("claude-opus-5-5", inputJSON, false)
	if got := gjson.GetBytes(out, "messages.1.role").String(); got != "system" {
		t.Fatalf("messages.1.role = %q, want system; output=%s", got, string(out))
	}
	if got := gjson.GetBytes(out, "messages.1.content.0.cache_control.type").String(); got != "ephemeral" {
		t.Fatalf("messages.1.content.0.cache_control.type = %q, want ephemeral; output=%s", got, string(out))
	}
}

func TestClaudeChatPlacementParallelToolResults(t *testing.T) {
	payload := []byte(`{"messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","tool_calls":[{"type":"function","id":"a","function":{"name":"one","arguments":"{}"}},{"type":"function","id":"b","function":{"name":"two","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"first"},
		{"role":"developer","content":"middle"},
		{"role":"tool","tool_call_id":"b","content":"second"},
		{"role":"assistant","content":"done"},
		{"role":"system","content":"tail"}
	]}`)
	body, err := ConvertOpenAIRequestToClaudeChecked("claude-sonnet-5", payload, false)
	if err != nil {
		t.Fatal(err)
	}
	root := gjson.ParseBytes(body)
	if root.Get("messages.#.role").Raw != `["user","assistant","user","system","assistant"]` ||
		root.Get("messages.2.content.#.tool_use_id").Raw != `["a","b"]` ||
		root.Get("messages.3.content.0.text").String() != "middle" || root.Get("system.0.text").String() != "tail" {
		t.Fatalf("misplaced instruction or split tool results: %s", body)
	}
}
