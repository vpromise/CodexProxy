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

func TestRestoreCooldownInvalidatedWhileLoading(t *testing.T) {
	for _, change := range []string{"reset", "reset then failure", "replace registration", "late registration", "different provider"} {
		for _, model := range []string{"", "gpt-test"} {
			t.Run(change+"/"+model, func(t *testing.T) {
				ctx := t.Context()
				m := NewManager(nil, nil, nil)
				id := t.Name()
				register := func() {
					t.Helper()
					if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
						t.Fatal(err)
					}
				}
				if change != "late registration" {
					register()
				}
				deadline := time.Now().Add(time.Hour)
				record := CooldownStateRecord{AuthID: id, Provider: "codex", Model: model, NextRetryAfter: deadline, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline}}
				if change == "different provider" {
					record.Provider = "claude"
				}
				store := &cooldownRestoreStore{}
				store.load = []CooldownStateRecord{record}
				store.onLoad = func() {
					switch change {
					case "reset", "reset then failure":
						if _, _, err := m.ResetQuota(ctx, id); err != nil {
							t.Fatal(err)
						}
						if change == "reset then failure" {
							m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 503, Message: "service unavailable"}})
						}
					case "replace registration":
						m.Remove(ctx, id)
						register()
					case "late registration":
						register()
					}
				}
				m.SetCooldownStateStore(store)
				if err := m.RestoreCooldownStates(ctx); err != nil {
					t.Fatal(err)
				}
				got, _ := m.GetByID(id)
				if got.Quota.Exceeded || (got.ModelStates[model] != nil && got.ModelStates[model].Quota.Exceeded) {
					t.Fatal("restored stale quota")
				}
				if change == "reset then failure" {
					failure := got.LastError
					if model != "" && got.ModelStates[model] != nil {
						failure = got.ModelStates[model].LastError
					}
					if failure == nil || failure.HTTPStatus != 503 {
						t.Fatal("lost live failure")
					}
				} else if got.Unavailable || len(store.savedRecords()) != 0 {
					t.Fatal("stale cooldown survived invalidation")
				}
			})
		}
	}
}

func TestRestoreCooldownPublishedAlias(t *testing.T) {
	const alias = "restore-test-alias"
	const target = "restore-test-target"
	for _, mode := range []string{"alias", "alias and target", "unpublished", "also a target"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			routes := []*registry.ModelInfo{{ID: alias}}
			aliases := []internalconfig.OAuthModelAlias{{Name: target, Alias: alias}}
			if mode == "also a target" {
				routes = append(routes, &registry.ModelInfo{ID: "restore-test-other"})
				aliases = append(aliases, internalconfig.OAuthModelAlias{Name: alias, Alias: "restore-test-other"})
			}
			m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{"codex": aliases})
			id := t.Name()
			if _, err := m.Register(t.Context(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
				t.Fatal(err)
			}
			reg := registry.GetGlobalRegistry()
			if mode != "unpublished" {
				reg.RegisterClient(id, "codex", routes)
				t.Cleanup(func() { reg.UnregisterClient(id) })
			}
			auth, _ := m.GetByID(id)
			if key := m.selectionModelKeyForAuth(auth, alias); key != target {
				t.Fatalf("fixture resolved %q", key)
			}
			deadline := time.Now().Add(time.Hour)
			records := []CooldownStateRecord{{AuthID: id, Model: alias + "(high)", NextRetryAfter: deadline, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: deadline}}}
			if mode == "alias and target" {
				records = append(records, CooldownStateRecord{AuthID: id, Model: target, NextRetryAfter: deadline.Add(-time.Minute)})
			}
			m.SetCooldownStateStore(&recordingCooldownStateStore{load: records})
			if err := m.RestoreCooldownStates(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, _ := m.GetByID(id)
			want := target
			if mode == "unpublished" || mode == "also a target" {
				want = alias
			} else if count := reg.GetModelCount(alias); count != 0 {
				t.Errorf("available aliases after restore = %d", count)
			}
			if state := got.ModelStates[want]; len(got.ModelStates) != 1 || state == nil || !state.NextRetryAfter.Equal(deadline) || !state.Quota.Exceeded {
				t.Fatalf("want single cooldown on %q, got %v", want, got.ModelStates)
			}
		})
	}
}

func TestRestoreCooldownRespectsLiveAccountAndStore(t *testing.T) {
	for _, mode := range []string{"live deadline", "store replaced"} {
		t.Run(mode, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			ctx := t.Context()
			id := t.Name()
			if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive}); err != nil {
				t.Fatal(err)
			}
			store := &cooldownRestoreStore{}
			store.load = []CooldownStateRecord{{AuthID: id, NextRetryAfter: time.Now().Add(time.Minute), Reason: "old"}}
			other := &recordingCooldownStateStore{}
			var live *Auth
			store.onLoad = func() {
				if mode == "store replaced" {
					m.SetCooldownStateStore(other)
					return
				}
				delay := 10 * time.Minute
				m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", RetryAfter: &delay, Error: &Error{HTTPStatus: 503, Message: "live"}})
				live, _ = m.GetByID(id)
				if !live.NextRetryAfter.After(store.load[0].NextRetryAfter) {
					t.Fatal("fixture has no later live deadline")
				}
			}
			m.SetCooldownStateStore(store)
			if err := m.RestoreCooldownStates(ctx); err != nil {
				t.Fatal(err)
			}
			got, _ := m.GetByID(id)
			if mode == "store replaced" {
				if got.Unavailable || other.saveCount.Load() != 0 {
					t.Fatal("previous store restored into replacement")
				}
			} else if !got.NextRetryAfter.Equal(live.NextRetryAfter) || got.LastError == nil || got.LastError.HTTPStatus != 503 || got.accountCooldown != live.accountCooldown {
				t.Fatal("stale record replaced live account failure")
			}
		})
	}
}
