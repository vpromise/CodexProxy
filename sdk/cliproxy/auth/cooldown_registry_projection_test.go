package auth

import (
	"context"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
)

func TestRestoreAndClearCooldownPublishRegistryAvailability(t *testing.T) {
	for _, clear := range []string{"quota reset", "cooling disabled"} {
		t.Run(clear, func(t *testing.T) {
			ctx := context.Background()
			manager := NewManager(nil, nil, nil)
			reg := registry.GetGlobalRegistry()
			model, id, sibling := t.Name()+" model", t.Name()+" primary", t.Name()+" sibling"
			register := func(id string) {
				t.Helper()
				_, err := manager.Register(ctx, &Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": "original"}})
				if err != nil {
					t.Fatal(err)
				}
				reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
			}
			register(id)

			deadline := time.Now().Add(time.Hour)
			manager.SetCooldownStateStore(&recordingCooldownStateStore{load: []CooldownStateRecord{{
				AuthID: id, Model: model, NextRetryAfter: deadline,
				Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline},
			}}})
			if err := manager.RestoreCooldownStates(ctx); err != nil {
				t.Fatal(err)
			}
			if got := reg.GetModelCount(model); got != 0 {
				t.Errorf("available after restore = %d, want 0", got)
			}
			register(sibling)
			if got := reg.GetModelCount(model); got != 1 {
				t.Errorf("available with healthy sibling = %d, want 1", got)
			}
			restored, _ := manager.GetByID(id)

			if clear == "quota reset" {
				if _, _, err := manager.ResetQuota(ctx, id); err != nil {
					t.Fatal(err)
				}
			} else {
				manager.SetConfig(&internalconfig.Config{DisableCooling: true})
			}
			if got := reg.GetModelCount(model); got != 2 {
				t.Errorf("available after clearing cooldown = %d, want 2", got)
			}

			// A deferred publication from the restore must use current state
			// even if the credential has been replaced in the meantime.
			if _, err := manager.Update(ctx, &Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": "replacement"}}); err != nil {
				t.Fatal(err)
			}
			manager.publishAuthModelStates(restored)
			if got := reg.GetModelCount(model); got != 2 {
				t.Errorf("available after late publication = %d, want 2", got)
			}
		})
	}
}
