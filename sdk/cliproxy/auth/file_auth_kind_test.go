package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestAPIKeyRefreshIsolation(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	exec := &countingRefreshExecutor{id: "codex"}
	m.RegisterExecutor(exec)
	base, err := m.Register(ctx, &Auth{ID: "switch", Provider: "codex", Metadata: map[string]any{"auth_kind": "oauth", "access_token": "old", "refresh_token": "fixture", "refresh_interval": 1}})
	if err != nil {
		t.Fatal(err)
	}
	key := base.Clone()
	key.Metadata["auth_kind"] = "apikey"
	key, err = m.Update(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	late := base.Clone()
	late.Metadata["access_token"] = "late"
	late.LastRefreshedAt = time.Now()
	if got := MergeRefreshedAuth(base, key, late); got.AuthKind() != AuthKindAPIKey || authAccessToken(got) != "old" {
		t.Error("merge accepted obsolete OAuth refresh")
	}
	if _, err = m.UpdateRefreshedAuth(ctx, base, late); err != nil {
		t.Fatal(err)
	}
	got, _ := m.GetByID(key.ID)
	if got.AuthKind() != AuthKindAPIKey || authAccessToken(got) != "old" || !got.LastRefreshedAt.IsZero() {
		t.Error("late refresh overwrote API key")
	}
	if m.shouldRefresh(key, time.Now()) || m.markRefreshPending(key.ID, time.Now()) {
		t.Error("scheduled an API key refresh")
	}
	if _, ok := m.tryRefreshAfterUnauthorized(ctx, key, &Error{HTTPStatus: http.StatusUnauthorized}, false); ok {
		t.Error("retried API key via OAuth")
	}
	m.refreshAuth(ctx, key.ID)
	if exec.refreshCalls.Load() != 0 {
		t.Fatal("API key reached refresh executor")
	}
}
