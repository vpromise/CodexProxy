package auth

import (
	"strings"
	"testing"
	"time"
)

func TestMixedUnavailableSummary(t *testing.T) {
	now := time.Now()
	next := now.Add(time.Minute)
	a := &Auth{ID: "private", Unavailable: true, NextRetryAfter: next, LastError: &Error{HTTPStatus: 503, Message: "secret"}}
	q := &Auth{ID: "private2", Unavailable: true, NextRetryAfter: next, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: next}}
	_, err := getAvailableAuths([]*Auth{a, q, {ID: "disabled", Disabled: true}}, "codex", "example", now)
	if err == nil || !strings.Contains(err.Error(), "temporary overload (1), quota cooldown (1), other (1)") || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unexpected error %v", err)
	}
	_, err = getAvailableAuths([]*Auth{a}, "codex", "example", now)
	if err == nil || strings.Contains(err.Error(), "blocked:") {
		t.Fatalf("unexpected single cause %v", err)
	}
	_, err = getAvailableAuths([]*Auth{a, q}, "codex", "example", now)
	if !IsModelCooldownError(err) || IsQuotaCooldownError(err) {
		t.Fatalf("lost mixed timed cooldown %v", err)
	}
	_, err = getAvailableAuths([]*Auth{q}, "codex", "example", now)
	if !IsQuotaCooldownError(err) {
		t.Fatalf("lost cooldown %v", err)
	}
}
