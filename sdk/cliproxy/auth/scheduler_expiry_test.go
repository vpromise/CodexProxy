package auth

import (
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func schedulerExpiryAuth(id string, expiry time.Time) *Auth {
	a := &Auth{ID: id, Provider: "codex", Status: StatusActive,
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"access_token": "synthetic-" + id}}
	if !expiry.IsZero() {
		a.Metadata["expired"] = expiry.UTC().Format(time.RFC3339Nano)
	}
	return a
}

// Benchmark both the ready-token check and a full scheduler pick. Populate
// the shard through the normal indexing path before starting either timer.
func BenchmarkSchedulerReadyTokenExpiry(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			now := time.Now()
			s := newAuthScheduler(&RoundRobinSelector{})
			for i := 0; i < n; i++ {
				s.upsertAuth(schedulerExpiryAuth(strconv.Itoa(i), now.Add(time.Hour+time.Duration(i)*time.Second)))
			}
			ctx := b.Context()
			opts := cliproxyexecutor.Options{}
			if _, err := s.pickSingle(ctx, "codex", "", opts, nil); err != nil {
				b.Fatal(err)
			}
			shard := s.providers["codex"].modelShards[""]
			if len(shard.entries) != n {
				b.Fatalf("indexed %d of %d credentials", len(shard.entries), n)
			}
			b.Run("check", func(b *testing.B) {
				for b.Loop() {
					shard.promoteExpiredLocked(now)
				}
			})
			b.Run("pick", func(b *testing.B) {
				for b.Loop() {
					if _, err := s.pickSingle(ctx, "codex", "", opts, nil); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func TestSchedulerExpirySkipsEarlyScans(t *testing.T) {
	now := time.Now().UTC()
	first := now.Add(time.Hour)
	second := first.Add(time.Hour)
	shard := &modelScheduler{entries: make(map[string]*scheduledAuth)}
	for _, a := range []*Auth{schedulerExpiryAuth("a", first), schedulerExpiryAuth("b", first), schedulerExpiryAuth("c", second), schedulerExpiryAuth("no-expiry", time.Time{})} {
		shard.upsertEntryLocked(buildScheduledAuthMeta(a), now)
	}
	checkEarly := func(at time.Time) {
		t.Helper()
		if allocs := testing.AllocsPerRun(10, func() { shard.promoteExpiredLocked(at) }); allocs != 0 {
			t.Errorf("before expiry: %v allocations per check, want zero", allocs)
		}
	}
	checkEarly(first.Add(-time.Nanosecond))
	if shard.entries["a"].state != scheduledStateReady {
		t.Fatal("demoted before expiry")
	}
	shard.promoteExpiredLocked(first)
	for _, id := range []string{"a", "b"} {
		if shard.entries[id].state != scheduledStateBlocked {
			t.Fatalf("%s still ready at expiry", id)
		}
	}
	if shard.entries["c"].state != scheduledStateReady {
		t.Fatal("later token demoted early")
	}
	checkEarly(second.Add(-time.Nanosecond))
	shard.promoteExpiredLocked(second)
	if shard.entries["c"].state != scheduledStateBlocked || shard.entries["no-expiry"].state != scheduledStateReady {
		t.Fatal("second deadline did not isolate the expiring token")
	}
	checkEarly(second.Add(time.Hour))
}

func TestSchedulerExpiryTracksUpdatedDeadlines(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	first, second, third := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
	shard := &modelScheduler{entries: make(map[string]*scheduledAuth)}
	put := func(a *Auth) { shard.upsertEntryLocked(buildScheduledAuthMeta(a), now) }
	put(schedulerExpiryAuth("changed", first))
	put(schedulerExpiryAuth("changed", third))
	put(schedulerExpiryAuth("removed", first))
	shard.removeEntryLocked("removed")
	put(schedulerExpiryAuth("static", first))
	static := schedulerExpiryAuth("static", first)
	static.Attributes[AttributeAuthKind] = AuthKindAPIKey
	put(static)
	shard.promoteExpiredLocked(first)
	if !shard.nextTokenExpiry.Equal(third) {
		t.Fatalf("after refresh and removal got deadline %v, want %v", shard.nextTokenExpiry, third)
	}
	if shard.entries["changed"].state != scheduledStateReady || shard.entries["static"].state != scheduledStateReady {
		t.Fatal("old deadline blocked refreshed token or static key")
	}
	// Same ID and scheduling priority. The JWT expires before the metadata date.
	earlier := schedulerExpiryAuth("changed", third)
	earlier.Metadata["access_token"] = makeTestJWT(second.Unix())
	shard.upsertEntryLocked(buildScheduledAuthMeta(earlier), first)
	if !shard.nextTokenExpiry.Equal(second) {
		t.Fatalf("earlier deadline ignored: %v", shard.nextTokenExpiry)
	}
	shard.promoteExpiredLocked(second)
	if !shard.nextTokenExpiry.IsZero() {
		t.Fatal("static key or expired token retained a deadline")
	}
	if shard.entries["changed"].state != scheduledStateBlocked {
		t.Fatal("missed earlier JWT deadline")
	}
	shard.promoteExpiredLocked(third)
	if shard.entries["static"].state != scheduledStateReady {
		t.Fatal("applied OAuth expiry after API key switch")
	}
}

func TestSchedulerExpiryTracksCooldownRecovery(t *testing.T) {
	now := time.Now().UTC()
	retry, expiry := now.Add(time.Hour), now.Add(2*time.Hour)
	shard := &modelScheduler{entries: make(map[string]*scheduledAuth)}
	for _, id := range []string{"valid", "expired"} {
		a := schedulerExpiryAuth(id, expiry)
		if id == "expired" {
			a = schedulerExpiryAuth(id, retry)
		}
		a.Unavailable = true
		a.NextRetryAfter = retry
		shard.upsertEntryLocked(buildScheduledAuthMeta(a), now)
	}
	if len(shard.blocked) != 2 {
		t.Fatal("expected two blocked credentials")
	}
	if !shard.nextTokenExpiry.IsZero() {
		t.Fatal("blocked credentials contributed a ready deadline")
	}
	shard.promoteExpiredLocked(retry)
	if !shard.nextTokenExpiry.Equal(expiry) {
		t.Fatal("missing deadline after cooldown")
	}
	if shard.entries["valid"].state != scheduledStateReady || shard.entries["expired"].state != scheduledStateBlocked {
		t.Fatal("cooldown recovery ignored token lifetime")
	}
	shard.promoteExpiredLocked(expiry)
	if shard.entries["valid"].state != scheduledStateBlocked {
		t.Fatal("recovered token stayed ready past expiry")
	}
}

func TestSchedulerExpiryRefreshAndReload(t *testing.T) {
	ctx := t.Context()
	const id = "expiry-reload"
	now := time.Now().UTC()
	first, second, third := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
	store := &schedulerLoadStore{auths: []*Auth{schedulerExpiryAuth(id, first)}}
	m := NewManager(store, nil, nil)
	if err := m.Load(ctx); err != nil {
		t.Fatal(err)
	}
	pick := func() {
		t.Helper()
		if a, err := m.scheduler.pickSingle(ctx, "codex", "", cliproxyexecutor.Options{}, nil); err != nil || a == nil || a.ID != id {
			t.Fatalf("pick: %v", err)
		}
	}
	stateAt := func(at time.Time) scheduledState {
		m.scheduler.mu.Lock()
		defer m.scheduler.mu.Unlock()
		return m.scheduler.providers["codex"].ensureModelLocked("", at).entries[id].state
	}
	pick()
	base, _ := m.GetByID(id)
	renewed := base.Clone()
	renewed.Metadata["access_token"] = "renewed"
	renewed.Metadata["expired"] = third.Format(time.RFC3339Nano)
	saved, err := m.UpdateRefreshedAuth(ctx, base, renewed)
	if err != nil {
		t.Fatal(err)
	}
	if stateAt(first) != scheduledStateReady {
		t.Fatal("refresh retained obsolete expiry")
	}
	store.auths = []*Auth{schedulerExpiryAuth(id, second)}
	if err := m.Load(ctx); err != nil {
		t.Fatal(err)
	}
	pick()
	m.scheduler.upsertAuth(saved)
	if stateAt(second) != scheduledStateBlocked {
		t.Fatal("stale pre-reload snapshot hid an earlier deadline")
	}
}

// Readers can see either snapshot during replacement. The permanently valid
// sibling makes every pick possible, even while the other token is expired.
func TestSchedulerExpiryConcurrentReplacement(t *testing.T) {
	now := time.Now()
	stable := schedulerExpiryAuth("stable", now.Add(time.Hour))
	valid := schedulerExpiryAuth("changing", now.Add(2*time.Hour))
	expired := schedulerExpiryAuth("changing", now.Add(-time.Hour))
	s := newSchedulerForTest(&RoundRobinSelector{}, stable, valid)
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for i := 0; i < 100; i++ {
			s.upsertAuth(expired)
			s.upsertAuth(valid)
		}
	}()
	close(start)
	for i := 0; i < 400; i++ {
		a, err := s.pickSingle(t.Context(), "codex", "", cliproxyexecutor.Options{}, nil)
		if err != nil || a == nil || !a.HasValidAccessToken(now) {
			t.Errorf("pick %d returned no usable token: %v", i, err)
			break
		}
	}
	<-done
}
