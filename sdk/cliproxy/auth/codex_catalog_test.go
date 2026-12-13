package auth

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

const catalogMissBody = `{"detail":"private trace","error":{"type":"invalid_request_error","code":"model_not_found","message":"The 'test-model' model is not supported when using Codex with a ChatGPT account.","subreason":"model_not_in_accessible_catalog"}}`

func TestCodexCatalogMissSelection(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	m.RegisterExecutor(schedulerProviderTestExecutor{provider: "codex"})
	id, model := t.Name(), "test-model"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model, Object: "model"}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 400, Message: catalogMissBody}})
	a, _ := m.GetByID(id)
	state := a.ModelStates[model]
	if state == nil {
		t.Fatal("missing model state")
	}
	if ttl := state.NextRetryAfter.Sub(state.UpdatedAt); ttl != 5*time.Minute {
		t.Errorf("catalog miss TTL = %s", ttl)
	}
	now := time.Now()
	if !m.ModelUnavailableForDiscovery(a, model, now) || m.ModelUnavailableForDiscovery(a, model, now.Add(6*time.Minute)) {
		t.Error("catalog exclusion did not expire in the discovery view")
	}
	if blocked, _, _ := isAuthBlockedForModel(a, model, now.Add(6*time.Minute)); blocked {
		t.Error("model still blocked after cache expiry")
	}
	check := func(path string, err error) {
		t.Helper()
		if err == nil || statusCodeFromError(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "model_not_found") || strings.Contains(err.Error(), "private trace") {
			t.Errorf("%s: want sanitized 400 model_not_found, got %v", path, err)
		}
	}
	opts := cliproxyexecutor.Options{}
	_, err := m.scheduler.pickSingle(ctx, "codex", model, opts, nil)
	check("scheduled", err)
	_, _, err = m.scheduler.pickMixed(ctx, []string{"codex", "claude"}, model, opts, nil)
	check("mixed", err)
	_, err = m.availableAuthsForRouteModel([]*Auth{a}, "codex", model, now)
	check("resolved", err)
	_, err = getAvailableAuths([]*Auth{a}, "codex", model, now)
	check("selector", err)
	other := &Auth{ID: t.Name() + "-other", Provider: "codex", Status: StatusActive}
	if picks, e := m.availableAuthsForRouteModel([]*Auth{a, other}, "codex", model, now); e != nil || len(picks) != 1 || picks[0] != other {
		t.Errorf("healthy account not selected: %v", e)
	}
	// A healthy account outside the request must not affect the outcome.
	reg.RegisterClient(other.ID, "codex", []*registry.ModelInfo{{ID: model, Object: "model"}})
	t.Cleanup(func() { reg.UnregisterClient(other.ID) })
	m.scheduler.upsertAuth(other)
	_, err = m.scheduler.pickSingle(ctx, "codex", model, opts, map[string]struct{}{other.ID: {}})
	check("filtered", err)
	if pick, e := m.scheduler.pickSingle(ctx, "codex", model, opts, nil); e != nil || pick.ID != other.ID {
		t.Errorf("eligible fallback not selected: %v", e)
	}
	other = other.Clone()
	other.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}
	if _, e := m.availableAuthsForRouteModel([]*Auth{a, other}, "codex", model, now); e == nil || statusCodeFromError(e) == 400 {
		t.Errorf("catalog error masked a quota block: %v", e)
	}
	m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, Success: true})
	if _, e := m.scheduler.pickSingle(ctx, "codex", model, opts, nil); e != nil {
		t.Errorf("successful request failed to restore selection: %v", e)
	}
}

func TestCodexCatalogMissScope(t *testing.T) {
	for _, tt := range []struct {
		name, provider, body string
		hint, want           time.Duration
	}{
		{"hint", "codex", catalogMissBody, time.Hour, time.Hour},
		{"other provider", "claude", catalogMissBody, 0, 12 * time.Hour},
		{"other reason", "codex", strings.Replace(catalogMissBody, "model_not_in_accessible_catalog", "other", 1), 0, 12 * time.Hour},
		{"other code", "codex", strings.Replace(catalogMissBody, "model_not_found", "other", 1), 0, 12 * time.Hour},
		{"plain text", "codex", "model is not supported: model_not_in_accessible_catalog", 0, 12 * time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			ctx := context.Background()
			id := t.Name()
			if _, err := m.Register(ctx, &Auth{ID: id, Provider: tt.provider, Status: StatusActive}); err != nil {
				t.Fatal(err)
			}
			m.MarkResult(ctx, Result{AuthID: id, Provider: tt.provider, Model: "test-model", Error: &Error{HTTPStatus: 400, Message: tt.body}, RetryAfter: &tt.hint})
			a, _ := m.GetByID(id)
			state := a.ModelStates["test-model"]
			if state == nil || state.NextRetryAfter.Sub(state.UpdatedAt) != tt.want {
				t.Errorf("unexpected TTL, want %v", tt.want)
			}
		})
	}
}
