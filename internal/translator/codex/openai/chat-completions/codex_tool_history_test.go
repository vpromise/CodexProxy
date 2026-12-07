package chat_completions

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestToolResultSurvivesInterveningUserMessage(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Call lookup_status."},
			{"role":"assistant","tool_calls":[{"id":"call_demo","type":"function","function":{"name":"lookup_status","arguments":"{}"}}]},
			{"role":"user","content":"When it finishes, report the status."},
			{"role":"tool","tool_call_id":"call_demo","content":"READY"}
		]
	}`)

	for _, tc := range []struct {
		name    string
		convert func(string, []byte, bool) ([]byte, error)
	}{
		{name: "codex", convert: ConvertOpenAIRequestToCodexChecked},
		{name: "legacy", convert: func(model string, input []byte, stream bool) ([]byte, error) {
			return ConvertOpenAIRequestToCodex(model, input, stream), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, errConvert := tc.convert("gpt-5.6-sol", input, true)
			if errConvert != nil {
				t.Fatalf("convert error = %v", errConvert)
			}
			items := gjson.GetBytes(out, "input").Array()
			if len(items) != 4 {
				t.Fatalf("expected 4 input items (user, function_call, user, function_call_output), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
			}
			if items[0].Get("type").String() != "message" || items[0].Get("role").String() != "user" {
				t.Fatalf("item 0 = %s, want user message", items[0].Raw)
			}
			if items[1].Get("type").String() != "function_call" || items[1].Get("call_id").String() != "call_demo" {
				t.Fatalf("item 1 = %s, want function_call call_demo", items[1].Raw)
			}
			if items[2].Get("type").String() != "message" || items[2].Get("role").String() != "user" || items[2].Get("content.0.text").String() != "When it finishes, report the status." {
				t.Fatalf("item 2 = %s, want intervening user message", items[2].Raw)
			}
			if items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "call_demo" || items[3].Get("output").String() != "READY" {
				t.Fatalf("item 3 = %s, want function_call_output call_demo READY", items[3].Raw)
			}
		})
	}
}

func TestCustomAndShortenedToolResultSurvivesInterveningUserMessage(t *testing.T) {
	longCustomID := strings.Repeat("c", 70) + "_custom"
	longFuncID := strings.Repeat("f", 70) + "_func"
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Run both tools."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"` + longCustomID + `","type":"custom","custom":{"name":"apply_patch","input":"patch"}},
				{"id":"` + longFuncID + `","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"user","content":"Still waiting on both."},
			{"role":"tool","tool_call_id":"` + longCustomID + `","content":"patched"},
			{"role":"tool","tool_call_id":"` + longFuncID + `","content":"done"}
		]
	}`)

	out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-6.1-sol", input, true)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
	}
	items := gjson.GetBytes(out, "input").Array()
	if len(items) != 6 {
		t.Fatalf("expected 6 input items, got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
	}
	customCallID := items[1].Get("call_id").String()
	funcCallID := items[2].Get("call_id").String()
	if len(customCallID) == 0 || len(customCallID) > 64 || len(funcCallID) == 0 || len(funcCallID) > 64 {
		t.Fatalf("expected shortened call_ids <= 64, got custom=%q func=%q", customCallID, funcCallID)
	}
	if items[4].Get("type").String() != "custom_tool_call_output" || items[4].Get("call_id").String() != customCallID || items[4].Get("output").String() != "patched" {
		t.Fatalf("item 4 = %s, want custom_tool_call_output for %q", items[4].Raw, customCallID)
	}
	if items[5].Get("type").String() != "function_call_output" || items[5].Get("call_id").String() != funcCallID || items[5].Get("output").String() != "done" {
		t.Fatalf("item 5 = %s, want function_call_output for %q", items[5].Raw, funcCallID)
	}
}

func TestToolResultsMatchAcrossTwoDistinctBatchesWithInterleavedUserTurns(t *testing.T) {
	input := []byte(`{
		"messages": [
			{"role":"user","content":"Start first tool."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_batch_1","type":"function","function":{"name":"lookup_a","arguments":"{}"}}
			]},
			{"role":"user","content":"Also start second tool while waiting."},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"call_batch_2","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
			]},
			{"role":"user","content":"Report both results."},
			{"role":"tool","tool_call_id":"call_batch_1","content":"result_1"},
			{"role":"tool","tool_call_id":"call_batch_2","content":"result_2"}
		]
	}`)

	out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
	}
	items := gjson.GetBytes(out, "input").Array()
	if len(items) != 7 {
		t.Fatalf("expected 7 input items, got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
	}
	if items[5].Get("type").String() != "function_call_output" || items[5].Get("call_id").String() != "call_batch_1" || items[5].Get("output").String() != "result_1" {
		t.Fatalf("item 5 = %s, want function_call_output call_batch_1 result_1", items[5].Raw)
	}
	if items[6].Get("type").String() != "custom_tool_call_output" || items[6].Get("call_id").String() != "call_batch_2" || items[6].Get("output").String() != "result_2" {
		t.Fatalf("item 6 = %s, want custom_tool_call_output call_batch_2 result_2", items[6].Raw)
	}
}

func TestIDLessToolOutputDoesNotMatchAfterInterveningUserMessageOrAcrossBatches(t *testing.T) {
	t.Run("intervening user closes id-less window without dropping explicit match", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"user","content":"Call tool."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Intervening note."},
				{"role":"tool","content":"stale_idless"},
				{"role":"tool","tool_call_id":"call_1","content":"explicit_result"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 4 {
			t.Fatalf("expected 4 input items (id-less output dropped, explicit kept), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
		if items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "call_1" || items[3].Get("output").String() != "explicit_result" {
			t.Fatalf("item 3 = %s, want explicit_result for call_1", items[3].Raw)
		}
	})

	t.Run("id-less output in second batch does not match unresolved call from first batch", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_1","type":"function","function":{"name":"lookup_a","arguments":"{}"}}
				]},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_2","type":"function","function":{"name":"lookup_b","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_2","content":"res_2"},
				{"role":"tool","content":"extra_idless"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (extra id-less output dropped), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
		if items[2].Get("type").String() != "function_call_output" || items[2].Get("call_id").String() != "call_2" || items[2].Get("output").String() != "res_2" {
			t.Fatalf("item 2 = %s, want res_2 for call_2", items[2].Raw)
		}
	})
}

func TestReusedToolCallIDAcrossBatchesDoesNotAttachToWrongCall(t *testing.T) {
	t.Run("reused unresolved ID is ambiguous after intervening user message and is not guessed", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}
				]},
				{"role":"user","content":"Retry with lookup."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Waiting."},
				{"role":"tool","tool_call_id":"call_reused","content":"late_result"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 4 {
			t.Fatalf("expected 4 input items (ambiguous cross-turn output must be dropped), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
	})

	t.Run("reused unresolved ID matches immediate batch once and drops duplicate output", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"old patch"}}
				]},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_reused","content":"first_result"},
				{"role":"tool","tool_call_id":"call_reused","content":"second_duplicate"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (duplicate output must not fall back to older call), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
		if items[2].Get("type").String() != "function_call_output" || items[2].Get("call_id").String() != "call_reused" || items[2].Get("output").String() != "first_result" {
			t.Fatalf("item 2 = %s, want function_call_output first_result", items[2].Raw)
		}
	})

	t.Run("reused ID after prior call resolved still survives intervening user turn", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_reused","content":"r1"},
				{"role":"user","content":"Now patch."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_reused","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
				]},
				{"role":"user","content":"Tell me when patched."},
				{"role":"tool","tool_call_id":"call_reused","content":"r2"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 6 {
			t.Fatalf("expected 6 input items, got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
		if items[1].Get("type").String() != "function_call_output" || items[1].Get("output").String() != "r1" {
			t.Fatalf("item 1 = %s, want function_call_output r1", items[1].Raw)
		}
		if items[5].Get("type").String() != "custom_tool_call_output" || items[5].Get("output").String() != "r2" {
			t.Fatalf("item 5 = %s, want custom_tool_call_output r2", items[5].Raw)
		}
	})

	t.Run("ambiguous duplicate ID in newer batch invalidates earlier unresolved call", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_dup","type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Continue."},
				{"role":"assistant","content":null,"tool_calls":[
					{"id":"call_dup","type":"function","function":{"name":"lookup_a","arguments":"{}"}},
					{"id":"call_dup","type":"custom","custom":{"name":"apply_patch","input":"patch"}}
				]},
				{"role":"user","content":"Still waiting."},
				{"role":"tool","tool_call_id":"call_dup","content":"ambiguous_output"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 3 {
			t.Fatalf("expected 3 input items (ambiguous tool output must not attach to earlier call), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
	})

	t.Run("shortened over-length ID does not collide with legal ID in either batch order", func(t *testing.T) {
		longA := strings.Repeat("a", 70) + "_A"
		idB := shortenCodexCallIDIfNeeded(longA)

		cases := []struct {
			name      string
			firstName string
			firstID   string
			second    string
			secondID  string
		}{
			{name: "legal first then over-length", firstName: "tool_b", firstID: idB, second: "tool_a", secondID: longA},
			{name: "over-length first then legal", firstName: "tool_a", firstID: longA, second: "tool_b", secondID: idB},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				input := []byte(`{
					"messages": [
						{"role":"assistant","content":null,"tool_calls":[
							{"id":"` + tc.firstID + `","type":"function","function":{"name":"` + tc.firstName + `","arguments":"{}"}}
						]},
						{"role":"user","content":"Also run second tool."},
						{"role":"assistant","content":null,"tool_calls":[
							{"id":"` + tc.secondID + `","type":"function","function":{"name":"` + tc.second + `","arguments":"{}"}}
						]},
						{"role":"user","content":"Done?"},
						{"role":"tool","tool_call_id":"` + idB + `","content":"res_b"},
						{"role":"tool","tool_call_id":"` + longA + `","content":"res_a"}
					]
				}`)

				out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-6.1-sol", input, true)
				if errConvert != nil {
					t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
				}
				callIDByName := map[string]string{}
				outputIDByResult := map[string]string{}
				for _, item := range gjson.GetBytes(out, "input").Array() {
					switch item.Get("type").String() {
					case "function_call":
						callIDByName[item.Get("name").String()] = item.Get("call_id").String()
					case "function_call_output":
						outputIDByResult[item.Get("output").String()] = item.Get("call_id").String()
					}
				}
				if len(callIDByName) != 2 || len(outputIDByResult) != 2 {
					t.Fatalf("expected 2 calls and 2 outputs: %s", out)
				}
				if callIDByName["tool_a"] == callIDByName["tool_b"] {
					t.Fatalf("calls share call_id %q", callIDByName["tool_a"])
				}
				if callIDByName["tool_b"] != idB {
					t.Fatalf("legal call_id = %q, want unchanged %q", callIDByName["tool_b"], idB)
				}
				if outputIDByResult["res_a"] != callIDByName["tool_a"] || outputIDByResult["res_b"] != callIDByName["tool_b"] {
					t.Fatalf("results mismatched: calls=%v outputs=%v", callIDByName, outputIDByResult)
				}
			})
		}
	})
}

func TestSynthesizedMissingCallIDMatchesWithinSameBatchOnly(t *testing.T) {
	t.Run("explicit synthesized ID matches within same batch", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"tool","tool_call_id":"call_missing_0_0","content":"ok"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 2 {
			t.Fatalf("expected 2 input items (call + output), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
		if items[1].Get("type").String() != "function_call_output" || items[1].Get("call_id").String() != "call_missing_0_0" || items[1].Get("output").String() != "ok" {
			t.Fatalf("item 1 = %s, want function_call_output call_missing_0_0 ok", items[1].Raw)
		}
	})

	t.Run("synthesized ID does not match after intervening user message", func(t *testing.T) {
		input := []byte(`{
			"messages": [
				{"role":"assistant","content":null,"tool_calls":[
					{"type":"function","function":{"name":"lookup","arguments":"{}"}}
				]},
				{"role":"user","content":"Intervening message."},
				{"role":"tool","tool_call_id":"call_missing_0_0","content":"late"}
			]
		}`)

		out, errConvert := ConvertOpenAIRequestToCodexChecked("gpt-5.6-sol", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIRequestToCodexChecked() error = %v", errConvert)
		}
		items := gjson.GetBytes(out, "input").Array()
		if len(items) != 2 {
			t.Fatalf("expected 2 input items (synthesized ID output dropped across turns), got %d: %s", len(items), gjson.GetBytes(out, "input").Raw)
		}
	})
}
