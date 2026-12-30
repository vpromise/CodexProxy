package auth

import (
	"context"
	"testing"
	"time"
)

func TestQueuedRefreshOwner(t *testing.T) {
	for _, action := range []string{"replace", "rotate", "disable-reenable", "newer-pending", "unrelated-edit", "unchanged"} {
		t.Run(action, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			exec := &countingRefreshExecutor{id: "claude"}
			m.RegisterExecutor(exec)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Now()
			a, err := m.Register(ctx, claudeExpiryFixture("same", now.Add(-time.Minute)))
			if err != nil {
				t.Fatal(err)
			}
			loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
			loop.handleDueAuth(ctx, now, a.ID)
			if len(loop.jobs) != 1 {
				t.Fatal("missing original job")
			}
			patch := func(change func(*Auth)) {
				t.Helper()
				if _, err := m.PatchAuth(ctx, a.ID, a.RegistrationEpoch, func(current *Auth) error { change(current); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			var want int32
			var pending time.Time
			switch action {
			case "replace":
				m.Remove(ctx, a.ID)
				fresh := claudeExpiryFixture(a.ID, now.Add(30*24*time.Hour))
				fresh.Metadata["access_token"] = "new"
				fresh.Metadata["refresh_token"] = "new-refresh"
				pending = now.Add(time.Hour)
				fresh.NextRefreshAfter = pending
				if _, err := m.Register(ctx, fresh); err != nil {
					t.Fatal(err)
				}
			case "rotate":
				patch(func(a *Auth) { a.Metadata["refresh_token"] = "new-refresh" })
			case "disable-reenable":
				patch(func(a *Auth) { a.Disabled = true })
				patch(func(a *Auth) { a.Disabled = false })
			case "newer-pending":
				if !m.markRefreshPending(a.ID, now.Add(2*time.Minute)) {
					t.Fatal("failed to set newer marker")
				}
				current, _ := m.GetByID(a.ID)
				pending = current.NextRefreshAfter
			case "unrelated-edit":
				patch(func(a *Auth) { a.Label = "edited" })
				want = 1
			case "unchanged":
				want = 1
			}
			done := make(chan struct{})
			go func() { defer close(done); loop.worker(ctx) }()
			select {
			case <-loop.wakeCh:
			case <-time.After(3 * time.Second):
				cancel()
				<-done
				t.Fatal("worker did not finish")
			}
			cancel()
			<-done
			if got := exec.refreshCalls.Load(); got != want {
				t.Fatalf("refresh calls %d, want %d", got, want)
			}
			current, _ := m.GetByID(a.ID)
			if want == 0 && !current.NextRefreshAfter.Equal(pending) {
				t.Fatalf("pending deadline %v, want %v", current.NextRefreshAfter, pending)
			}
		})
	}
}

func TestQueuedRefreshCancellation(t *testing.T) {
	m := NewManager(nil, nil, nil)
	exec := &countingRefreshExecutor{id: "claude"}
	m.RegisterExecutor(exec)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Now()
	loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
	for i := 0; i <= cap(loop.jobs); i++ {
		id := string(rune('A' + i))
		if _, err := m.Register(ctx, claudeExpiryFixture(id, now.Add(-time.Minute))); err != nil {
			t.Fatal(err)
		}
		if i == cap(loop.jobs) {
			cancel()
		}
		loop.handleDueAuth(ctx, now, id)
	}
	loop.run(ctx)
	for i := 0; i <= cap(loop.jobs); i++ {
		a, _ := m.GetByID(string(rune('A' + i)))
		if !a.NextRefreshAfter.IsZero() {
			t.Fatalf("stale pending marker on %s", a.ID)
		}
	}
	if exec.refreshCalls.Load() != 0 {
		t.Fatal("canceled queue dispatched")
	}
}

func TestQueuedRefreshCancellationAfterDispatchRetainsBackoff(t *testing.T) {
	m := NewManager(nil, nil, nil)
	calls := 0
	m.RegisterExecutor(&claudeExpiryExecutor{schedulerProviderTestExecutor: schedulerProviderTestExecutor{provider: "claude"}, refresh: func(*Auth) error { calls++; return context.Canceled }})
	now := time.Now()
	a, err := m.Register(t.Context(), claudeExpiryFixture("dispatched", now.Add(-time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	loop := newAuthAutoRefreshLoop(m, time.Minute, 1)
	loop.handleDueAuth(t.Context(), now, a.ID)
	if len(loop.jobs) != 1 {
		t.Fatal("missing job")
	}
	loop.processJob(t.Context(), <-loop.jobs)
	current, _ := m.GetByID(a.ID)
	if calls != 1 || !current.NextRefreshAfter.Equal(now.Add(refreshPendingBackoff)) {
		t.Fatal("canceled network attempt lost its backoff")
	}
}
