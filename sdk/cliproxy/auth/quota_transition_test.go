package auth

import (
	"strconv"
	"testing"
	"time"
)

func TestQuotaTransitionFiltersOnlyElapsedWindows(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			now := time.Now().Truncate(time.Second)
			expired := strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)
			future := strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
			old, live := "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-7d-Utilization"
			signals := map[string]string{"Anthropic-Ratelimit-Unified-5h-Reset": expired, "Anthropic-Ratelimit-Unified-7d-Reset": future}
			if provider == "codex" {
				old, live = "X-Codex-Primary-Used-Percent", "X-Codex-Secondary-Used-Percent"
				signals = map[string]string{"X-Codex-Primary-Reset-After-Seconds": "30", "X-Codex-Secondary-Reset-At": future}
			}
			signals[old] = "100"
			signals[live] = "53"
			ctx := t.Context()
			m := NewManager(nil, nil, nil)
			source := &Auth{ID: "quota", Provider: provider, Metadata: map[string]any{"access_token": "fixture"}, Quota: QuotaState{ObservedAt: now.Add(-time.Hour), Signals: signals}}
			if _, err := m.Register(ctx, source); err != nil {
				t.Fatal(err)
			}
			for _, disabled := range []bool{true, false} {
				next := source.Clone()
				next.Disabled = disabled
				next.Quota = QuotaState{}
				got, err := m.Update(ctx, next)
				if err != nil {
					t.Fatal(err)
				}
				if got.Quota.Signals[old] != "" || got.Quota.Signals[live] != "53" || !got.Quota.ObservedAt.Equal(source.Quota.ObservedAt) {
					t.Fatalf("invalid quota snapshot after disabled=%t", disabled)
				}
			}
			if signals[old] != "100" {
				t.Fatal("input snapshot was mutated")
			}
		})
	}
}
