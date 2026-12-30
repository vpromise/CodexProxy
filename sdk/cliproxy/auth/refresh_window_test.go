package auth

import (
	"context"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestNativeClaudeBackgroundRefreshEligibility(t *testing.T) {
	now := time.Now()
	lead := time.Hour
	setRefreshLeadFactory(t, "claude", func() *time.Duration { return &lead })
	m := NewManager(nil, nil, nil)
	a := &Auth{ID: "oauth", Provider: "claude", Metadata: map[string]any{"access_token": "access", "refresh_token": "  ", "expires_at": now.Add(-time.Minute).Unix()}}
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
	loop.rebuild(now)
	if m.shouldRefresh(a, now) || len(loop.index) != 0 || m.markRefreshPending(a.ID, now) {
		t.Error("scheduled an unrenewable Claude token")
	}
	exec := &countingRefreshExecutor{id: "claude"}
	m.RegisterExecutor(exec)
	m.refreshAuth(t.Context(), a.ID)
	current, _ := m.GetByID(a.ID)
	if exec.refreshCalls.Load() != 0 || !current.LastRefreshedAt.IsZero() {
		t.Fatal("stale job manufactured a successful refresh")
	}
	external := a.Clone()
	external.Runtime = testRefreshEvaluator{}
	if _, ok := m.nextRefreshCheckAt(now, external, time.Minute); !ok {
		t.Fatal("custom evaluator excluded")
	}
	home := NewManager(nil, nil, nil)
	home.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	if _, ok := home.nextRefreshCheckAt(now, a, time.Minute); !ok {
		t.Fatal("Home renewal excluded")
	}
	a.Metadata["refreshToken"] = "valid"
	if _, err := m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	loop.rebuild(now)
	if !m.shouldRefresh(a, now) || len(loop.index) != 1 {
		t.Error("did not resume after camel-case refresh token restored")
	}
}

func TestNativeRefreshWindow(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lead := time.Hour
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })
	m := NewManager(nil, nil, nil)
	for _, tc := range []struct{ remaining, want time.Duration }{
		{20 * time.Minute, 10 * time.Minute}, {40 * time.Second, 30 * time.Second}, {10 * time.Second, 10 * time.Second}, {3 * time.Hour, 2 * time.Hour},
	} {
		a := &Auth{ID: "oauth", Provider: "codex", LastRefreshedAt: now, Metadata: map[string]any{"access_token": "access", "refresh_token": "valid", "expires_at": now.Add(tc.remaining).Unix()}}
		next, ok := nextRefreshCheckAt(now, a, time.Second)
		if !ok || !next.Equal(now.Add(tc.want)) || m.shouldRefresh(a, now) || !m.shouldRefresh(a, now.Add(tc.want)) {
			t.Errorf("remaining %v: queued %v, want %v", tc.remaining, next.Sub(now), tc.want)
		}
		delete(a.Metadata, "access_token")
		if !m.shouldRefresh(a, now) {
			t.Error("missing token delayed")
		}
	}
}

func TestNativeRefreshTimestampRestoreAndReplacement(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	ts := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	a := &Auth{ID: "oauth", Provider: "claude", Metadata: map[string]any{"access_token": "first", "last_refresh": 0, "lastRefreshedAt": ts.UnixMilli()}}
	reg, err := m.Register(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if !reg.LastRefreshedAt.Equal(ts) {
		t.Error("missing valid fallback timestamp")
	}
	b := &Auth{ID: a.ID, Provider: a.Provider, Metadata: map[string]any{"access_token": "first", "note": "updated"}}
	curr, err := m.Update(ctx, b)
	if err != nil || !curr.LastRefreshedAt.Equal(ts) {
		t.Fatalf("metadata edit lost timestamp: %v", err)
	}
	c := curr.Clone()
	c.Metadata["access_token"] = "other"
	c.Metadata["account_uuid"] = "new"
	curr, err = m.Update(ctx, c)
	if err != nil || !curr.LastRefreshedAt.IsZero() {
		t.Fatal("replacement inherited previous refresh")
	}
}

func TestNativeQuotaDisableCycle(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	a := &Auth{ID: "oauth", Provider: "claude", Metadata: map[string]any{"access_token": "one", "account_uuid": "first", "organization_uuid": "org"}}
	live := a.Clone()
	live.Quota = QuotaState{ObservedAt: time.Now(), Signals: map[string]string{"used": "50"}, Exceeded: true, NextRecoverAt: time.Now().Add(time.Hour)}
	if _, err := m.Register(ctx, live); err != nil {
		t.Fatal(err)
	}
	for _, disabled := range []bool{true, false} {
		b := a.Clone()
		b.Disabled = disabled
		got, err := m.Update(ctx, b)
		if err != nil || got.Quota.Signals["used"] != "50" || got.Quota.Exceeded || !got.Quota.NextRecoverAt.IsZero() {
			t.Fatalf("disable=%t lost observation or restored cooldown: %v", disabled, err)
		}
	}
	b := a.Clone()
	b.Metadata["account_uuid"] = "second"
	if got, err := m.Update(ctx, b); err != nil || len(got.Quota.Signals) != 0 {
		t.Error("cross-account quota leak")
	}
}

func TestNativeRefreshCappedTokenUnchanged(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(&mockCustomErrorExecutor{identifier: "codex"})
	lead := time.Hour
	setRefreshLeadFactory(t, "codex", func() *time.Duration { return &lead })
	now := time.Now()
	a, err := m.Register(t.Context(), &Auth{ID: "cap", Provider: "codex", Metadata: map[string]any{"access_token": "unchanged", "refresh_token": "renew", "expires_at": now.Add(20 * time.Minute).Unix()}})
	if err != nil {
		t.Fatal(err)
	}
	m.refreshAuth(t.Context(), a.ID)
	got, _ := m.GetByID(a.ID)
	if !got.LastRefreshedAt.IsZero() || got.NextRefreshAfter.Before(now.Add(9*time.Minute)) || got.NextRefreshAfter.After(now.Add(11*time.Minute)) {
		t.Fatalf("unchanged token bookkeeping: %v / %v", got.LastRefreshedAt, got.NextRefreshAfter)
	}
}

func TestRefreshTimestampAliasesAndPatch(t *testing.T) {
	m := NewManager(nil, nil, nil)
	now := time.Now().UTC().Truncate(time.Millisecond)
	a, err := m.Register(t.Context(), &Auth{ID: "patch", Provider: "codex", Metadata: map[string]any{"access_token": "old", "last_refresh": nil, "lastRefresh": now.UnixMilli()}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.PatchAuth(t.Context(), a.ID, a.RegistrationEpoch, func(v *Auth) error { v.Metadata["access_token"] = "new"; return nil })
	if err != nil || !got.LastRefreshedAt.IsZero() {
		t.Fatal("stale runtime refresh after token change", err)
	}
	if _, ok := authLastRefreshTimestamp(got); ok {
		t.Fatal("stale metadata timestamp survived")
	}
}
