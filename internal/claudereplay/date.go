package claudereplay

import (
	"fmt"
	"slices"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// replayDate proposes a date only for the assistant turn immediately preceding
// the tool results. restore must match that exact record and the full prefix
// before the proposed body can leave the store.
func (s *Store) replayDate(body []byte, messages []gjson.Result, scope Scope, refs references, records []record, at time.Time, render func(time.Time) string) ([]byte, time.Time, string) {
	if at.IsZero() || render == nil {
		return body, time.Time{}, ""
	}
	path := generatedReminderPath(messages, render(at))
	if path == "" {
		return body, time.Time{}, ""
	}
	if len(refs.calls) == 0 {
		return body, at, ""
	}
	if len(messages) < 3 || !toolResultsMatch(messages[len(messages)-1], refs.calls) {
		return body, time.Time{}, ""
	}
	var source *record
	binding := s.binding(scope)
	for i := range records {
		r := &records[i]
		if r.Binding != binding || r.MessageCount != len(messages)-2 || !matchesToolCalls(gjson.ParseBytes(r.Content).Array(), refs.calls) {
			continue
		}
		if source != nil {
			return body, time.Time{}, ""
		}
		source = r
	}
	if source == nil || source.DateGeneratedAt.IsZero() {
		return body, time.Time{}, ""
	}
	origin := source.DateGeneratedAt
	age := at.Sub(origin)
	if age < 0 || age >= time.Hour {
		return body, time.Time{}, ""
	}
	// Carry the original instant through same-day continuations as well. Later
	// turns must never renew the one-hour window.
	if render(origin) == render(at) {
		return body, origin, source.ID
	}
	// A timezone configuration change alone must not look like midnight.
	if origin.In(at.Location()).Format(time.DateOnly) != origin.Format(time.DateOnly) ||
		origin.AddDate(0, 0, 1).Format(time.DateOnly) != at.Format(time.DateOnly) {
		return body, time.Time{}, ""
	}
	candidate, err := sjson.SetBytes(body, path, render(origin))
	if err != nil {
		return body, time.Time{}, ""
	}
	return candidate, origin, source.ID
}

// Match the exact proxy reminder in its original slot. Never search arbitrary
// user text or tool output for something that looks like a date.
func generatedReminderPath(messages []gjson.Result, reminder string) string {
	for i, msg := range messages {
		if msg.Get("role").String() != "user" {
			continue
		}
		for j, part := range msg.Get("content").Array() {
			if part.Get("type").String() == "tool_result" {
				continue
			}
			if part.Get("type").String() == "text" && part.Get("text").String() == reminder {
				return fmt.Sprintf("messages.%d.content.%d.text", i, j)
			}
			break
		}
		break
	}
	return ""
}

func toolResultsMatch(message gjson.Result, calls []string) bool {
	if message.Get("role").String() != "user" {
		return false
	}
	seen := make(map[string]bool, len(calls))
	for _, part := range message.Get("content").Array() {
		if part.Get("type").String() != "tool_result" {
			continue
		}
		id := part.Get("tool_use_id").String()
		if seen[id] || !slices.Contains(calls, id) {
			return false
		}
		seen[id] = true
	}
	return len(seen) == len(calls)
}
