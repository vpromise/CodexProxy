package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
)

func TestReconcilePreservesAccountCooldown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"unauthorized", http.StatusUnauthorized},
		{"credential quota", http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager(nil, nil, nil)
			reg := registry.GetGlobalRegistry()
			id := t.Name()
			t.Cleanup(func() { reg.UnregisterClient(id) })
			reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "retained"}, {ID: "retired"}})
			_, err := manager.Register(ctx, &Auth{ID: id, Provider: "claude", ModelStates: map[string]*ModelState{
				"retained": {Status: StatusActive},
				"retired":  {Status: StatusError, LastError: &Error{HTTPStatus: http.StatusNotFound}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			manager.mu.Lock()
			auth := manager.auths[id]
			applyAuthFailureState(auth, &Error{HTTPStatus: tc.status}, nil, now, false)
			if tc.status == http.StatusTooManyRequests {
				auth.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}
			}
			_, _, deadline := authAvailabilityBlock(auth, now)
			manager.mu.Unlock()

			reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "retained"}})
			manager.ReconcileRegistryModelStates(ctx, id)
			got, _ := manager.GetByID(id)
			if got.ModelStates["retired"] != nil {
				t.Fatal("retired model state survived reconciliation")
			}
			if got.Status != StatusError || got.LastError == nil || got.LastError.HTTPStatus != tc.status || got.StatusMessage == "" {
				t.Fatalf("account state after reconcile = %s, %v, %q", got.Status, got.LastError, got.StatusMessage)
			}
			blocked, _, until := isAuthBlockedForModel(got, "retained", now)
			if !blocked || !until.Equal(deadline) {
				t.Fatalf("retained model blocked = %t until %v, want %v", blocked, until, deadline)
			}
			if blocked, _, _ := isAuthBlockedForModel(got, "retained", deadline.Add(time.Second)); blocked {
				t.Fatal("model is still blocked after the account cooldown expired")
			}
		})
	}
}
