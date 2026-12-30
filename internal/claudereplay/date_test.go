package claudereplay

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestPostgresVerifiedToolDate(t *testing.T) {
	dsn := os.Getenv("CODEXPROXY_TEST_CLAUDE_REPLAY_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("requires an isolated Claude replay PostgreSQL instance")
	}
	ctx := t.Context()
	key := bytes.Repeat([]byte{8}, 32)
	scope := Scope{Caller: "caller", Pool: fmt.Sprintf("date-%x", newID()), Account: "account", Endpoint: "endpoint", Model: "model"}
	openStore := func() *Store {
		s, err := open(ctx, dsn, key, []string{scope.Pool, scope.Pool + "-other"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	first, next := openStore(), openStore()
	origin := time.Date(2026, 12, 30, 23, 59, 59, 0, time.FixedZone("UTC+8", 8*3600))
	today := origin.Add(time.Second)
	reminder := func(at time.Time) string { return "generated " + at.Format(time.DateOnly) }
	user := func(at time.Time) string {
		return strings.Replace(originalUser, `"content":[`, `"content":[{"type":"text","text":"`+reminder(at)+`"},`, 1)
	}
	prepare := func(s *Store, sc Scope, input, body []byte, at time.Time) ([]byte, *Turn, error) {
		return s.PrepareWithDate(ctx, sc, input, body, at, reminder)
	}
	_, turn, err := prepare(first, scope, []byte(`{"input":"hello"}`), wrappedRequest(user(origin)), origin)
	if err != nil || turn == nil {
		t.Fatalf("first turn: %v", err)
	}
	handle := ReasoningItemID(turn.ResponseContext(ctx), "fixture", 1)
	turn.Complete(ctx, []byte("["+strings.Join([]string{firstBlock, secondBlock, toolBlock}, ",")+"]"))
	request := func(ref, call string) []byte {
		return []byte(fmt.Sprintf(`{"input":[{"type":"reasoning","id":%q},{"type":"function_call","call_id":%q},{"type":"function_call_output","call_id":%q}]}`, ref, call, call))
	}
	input := request(handle, "toolu_replay")
	body := wrappedRequest(user(today), assistant(secondBlock, toolBlock), doneTool)
	got, continued, err := prepare(next, scope, input, body, today)
	if err != nil || continued == nil || gjson.GetBytes(got, "messages.0.content.0.text").String() != reminder(origin) || gjson.GetBytes(got, "messages.1.content.0.data").String() != "synthetic-opaque-first" || gjson.GetBytes(got, "messages.2.content.0.content").String() != "result" {
		t.Fatalf("verified continuation failed: %v", err)
	}
	if !bytes.Contains(body, []byte(reminder(today))) {
		t.Fatal("mutated caller input")
	}
	plain := wrappedRequest(user(today))
	if got, _, err = prepare(next, scope, []byte(`{"input":"new"}`), plain, today); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("ordinary request changed: %v", err)
	}
	for _, change := range []func(*Scope){
		func(s *Scope) { s.Pool += "-other" }, func(s *Scope) { s.Caller = "other" }, func(s *Scope) { s.Account = "other" }, func(s *Scope) { s.Endpoint = "other" }, func(s *Scope) { s.Model = "other" },
	} {
		other := scope
		change(&other)
		_, _, err = prepare(next, other, input, body, today)
		assertReplayUnavailable(t, err)
	}
	for _, tc := range []struct {
		name        string
		input, body []byte
		at          time.Time
	}{
		{"expired", input, body, origin.Add(time.Hour)},
		{"caller date", input, body, time.Time{}},
		{"zone change", input, body, today.In(time.FixedZone("UTC+10", 10*3600))},
		{"wrong result", input, bytes.Replace(body, []byte(`"tool_use_id":"toolu_replay"`), []byte(`"tool_use_id":"other"`), 1), today},
		{"tool mismatch", request(handle, "wrong"), body, today},
		{"changed prompt", input, bytes.Replace(body, []byte("Original input"), []byte("edited"), 1), today},
		{"changed system", input, bytes.Replace(body, []byte("Original instructions"), []byte("edited"), 1), today},
		{"changed reminder", input, bytes.Replace(body, []byte(reminder(today)), []byte("custom date"), 1), today},
		{"changed tool", input, bytes.Replace(body, []byte("needle"), []byte("changed"), 1), today},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := prepare(next, scope, tc.input, tc.body, tc.at)
			assertReplayUnavailable(t, err)
		})
	}

	// The next signed tool turn must inherit the original deadline even on
	// another instance. Use the expanded first assistant message as history.
	tool2 := strings.ReplaceAll(toolBlock, "toolu_replay", "toolu_next")
	result2 := strings.ReplaceAll(doneTool, "toolu_replay", "toolu_next")
	handle2 := ReasoningItemID(continued.ResponseContext(ctx), "fixture", 1)
	continued.Complete(ctx, []byte("["+strings.Join([]string{firstBlock, secondBlock, tool2}, ",")+"]"))
	input2 := request(handle2, "toolu_next")
	body2 := wrappedRequest(user(today), assistant(firstBlock, secondBlock, toolBlock), doneTool, assistant(secondBlock, tool2), result2)
	got, _, err = prepare(first, scope, input2, body2, origin.Add(time.Hour-time.Second))
	if err != nil || gjson.GetBytes(got, "messages.3.content.0.data").String() != "synthetic-opaque-first" {
		t.Fatalf("second tool continuation: %v", err)
	}
	_, _, err = prepare(first, scope, input2, body2, origin.Add(time.Hour))
	assertReplayUnavailable(t, err)
	// Old rows without a generated timestamp do not gain date privileges.
	_, legacy, err := first.Prepare(ctx, scope, []byte(`{"input":"hello"}`), wrappedRequest(user(origin)))
	if err != nil || legacy == nil {
		t.Fatal(err)
	}
	oldID := ReasoningItemID(legacy.ResponseContext(ctx), "fixture", 1)
	legacy.Complete(ctx, []byte("["+strings.Join([]string{firstBlock, secondBlock, toolBlock}, ",")+"]"))
	_, _, err = prepare(next, scope, request(oldID, "toolu_replay"), body, today)
	assertReplayUnavailable(t, err)
}
