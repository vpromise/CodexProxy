package auth

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func recoveryResult(a *Auth, model string, start time.Time, status int) Result {
	r := Result{AuthID: a.ID, Provider: a.Provider, Model: model, AttemptStartedAt: start, Success: status == 0}
	if !r.Success {
		retry := 10 * time.Minute
		r.Error = &Error{HTTPStatus: status, Message: "synthetic failure"}
		r.RetryAfter = &retry
	}
	return bindResultAuth(r, a)
}

func recoveryFixture(t *testing.T) (*Manager, *Auth) {
	t.Helper()
	m := NewManager(nil, nil, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"disable_cooling": false, "access_token": "one"}})
	if err != nil {
		t.Fatal(err)
	}
	return m, a
}

func TestRecoveryOrderLateFailure(t *testing.T) {
	for _, model := range []string{"gpt-5", ""} {
		for _, status := range []int{429, 503} {
			t.Run(fmt.Sprintf("model=%s/late=%d", model, status), func(t *testing.T) {
				m, a := recoveryFixture(t)
				store := &recordingCooldownStateStore{}
				if !m.SwapCooldownStateStore(t.Context(), store, false) {
					t.Fatal("no cooldown store")
				}
				old := recoveryResult(a, model, time.Now().Add(-time.Minute), status)
				m.MarkResult(t.Context(), recoveryResult(a, model, time.Now(), 429))
				blocked, _ := m.GetByID(a.ID)
				if b, _, _ := isAuthBlockedForModel(blocked, model, time.Now()); !b {
					t.Fatal("missing initial cooldown")
				}
				ctx := logging.WithFreshResponseHeadersHolder(t.Context())
				logging.SetResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"12"}})
				m.MarkResult(ctx, recoveryResult(a, model, time.Now(), 0))
				before, _ := m.GetByID(a.ID)
				if b, _, _ := isAuthBlockedForModel(before, model, time.Now()); b {
					t.Fatal("newer success did not recover")
				}
				if before.Quota.Signals["X-Codex-Primary-Used-Percent"] != "12" {
					t.Fatal("recovery observation missing")
				}
				saves := store.saveCount.Load()
				lateCtx := logging.WithFreshResponseHeadersHolder(t.Context())
				logging.SetResponseHeaders(lateCtx, http.Header{"X-Codex-Primary-Used-Percent": {"99"}})
				m.MarkResult(lateCtx, old)
				after, _ := m.GetByID(a.ID)
				if b, _, _ := isAuthBlockedForModel(after, model, time.Now()); b {
					t.Fatal("late failure blocked recovered route")
				}
				if after.Failed != before.Failed+1 || after.Success != before.Success {
					t.Fatal("lost failure accounting")
				}
				if !reflect.DeepEqual(before.ModelStates, after.ModelStates) || !reflect.DeepEqual(before.Quota, after.Quota) || after.LastError != nil || saves != store.saveCount.Load() {
					t.Fatal("late failure changed recovered state or quota evidence")
				}
				m.MarkResult(t.Context(), recoveryResult(a, model, time.Now(), status))
				fresh, _ := m.GetByID(a.ID)
				if b, _, _ := isAuthBlockedForModel(fresh, model, time.Now()); !b {
					t.Fatal("fresh failure ignored")
				}
			})
		}
	}
}

func TestRecoveryOrderIndependentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		mutate func(*Result)
	}{
		{"credential quota", 429, func(r *Result) { r.CredentialScope = true }},
		{"active token", 401, nil},
		{"grant", 400, func(r *Result) { r.Error.Message = "invalid_grant" }},
		{"forced cooldown", 503, func(r *Result) { r.Error.Code = ErrorCodeForceCooldown }},
		{"other model", 429, func(r *Result) { r.Model = "gpt-4" }},
		{"legacy failure", 503, func(r *Result) { r.AttemptStartedAt = time.Time{} }},
		{"account failure", 503, func(r *Result) { r.Model = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, a := recoveryFixture(t)
			old := recoveryResult(a, "gpt-5", time.Now().Add(-time.Minute), tc.status)
			if tc.mutate != nil {
				tc.mutate(&old)
			}
			m.MarkResult(t.Context(), recoveryResult(a, "gpt-5", time.Now(), 429))
			m.MarkResult(t.Context(), recoveryResult(a, "gpt-5", time.Now(), 0))
			m.MarkResult(t.Context(), old)
			after, _ := m.GetByID(a.ID)
			if blocked, _, _ := isAuthBlockedForModel(after, old.Model, time.Now()); !blocked {
				t.Fatal("independent failure ignored")
			}
			if old.CredentialScope && after.Quota.Reason != "credential_quota" {
				t.Fatal("lost credential-wide quota")
			}
		})
	}
}

type recoveryOrderExecutor struct {
	noForkAliasTestExecutor
	started chan struct{}
	release chan struct{}
}

func (e *recoveryOrderExecutor) Execute(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	close(e.started)
	select {
	case <-e.release:
		return cliproxyexecutor.Response{}, &Error{HTTPStatus: 503, Message: "late failure"}
	case <-ctx.Done():
		return cliproxyexecutor.Response{}, ctx.Err()
	}
}

func TestRecoveryOrderConcurrentExecution(t *testing.T) {
	m, a := recoveryFixture(t)
	const model = "gpt-5"
	registerSchedulerModels(t, a.Provider, model, a.ID)
	exec := &recoveryOrderExecutor{noForkAliasTestExecutor: noForkAliasTestExecutor{id: a.Provider}, started: make(chan struct{}), release: make(chan struct{})}
	m.RegisterExecutor(exec)
	m.SetRetryConfig(0, 0, 0)
	m.RefreshSchedulerEntry(a.ID)
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, err := m.Execute(ctx, []string{a.Provider}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
		done <- err
	}()
	select {
	case <-exec.started:
	case err := <-done:
		t.Fatalf("not dispatched: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch stalled")
	}
	m.MarkResult(ctx, recoveryResult(a, model, time.Now(), 429))
	m.MarkResult(ctx, recoveryResult(a, model+"(high)", time.Now(), 0))
	close(exec.release)
	if err := <-done; err == nil {
		t.Fatal("the caller lost its failure")
	}
	if picked, err := m.scheduler.pickSingle(ctx, a.Provider, model, cliproxyexecutor.Options{}, nil); err != nil || picked == nil || picked.ID != a.ID {
		t.Fatalf("scheduler rejected recovered route: %v", err)
	}
}

func TestRecoveryOrderOnlyAfterRealRecovery(t *testing.T) {
	for _, kind := range []string{"healthy", "auxiliary", "unstamped", "same time", "newer attempt", "reset", "rotated", "new registration"} {
		t.Run(kind, func(t *testing.T) {
			m, a := recoveryFixture(t)
			const model = "gpt-5"
			if kind != "healthy" {
				m.MarkResult(t.Context(), recoveryResult(a, model, time.Now(), 503))
			}
			start := time.Now()
			success := recoveryResult(a, model, start, 0)
			old := recoveryResult(a, model, start.Add(-time.Minute), 429)
			switch kind {
			case "auxiliary":
				success.SkipQuotaObservation = true
			case "unstamped":
				success.AttemptStartedAt = time.Time{}
			case "same time":
				old.AttemptStartedAt = start
			case "newer attempt":
				old.AttemptStartedAt = time.Now().Add(time.Nanosecond)
			}
			m.MarkResult(t.Context(), success)
			current, _ := m.GetByID(a.ID)
			if kind == "auxiliary" && !current.ModelStates[model].Unavailable {
				t.Fatal("auxiliary success cleared generation cooldown")
			}
			switch kind {
			case "reset":
				if _, _, err := m.ResetQuota(t.Context(), a.ID); err != nil {
					t.Fatal(err)
				}
				m.MarkResult(t.Context(), old)
				got, _ := m.GetByID(a.ID)
				if blocked, _, _ := isAuthBlockedForModel(got, model, time.Now()); blocked {
					t.Fatal("pre-reset failure survived the reset")
				}
				return
			case "rotated", "new registration":
				var next *Auth
				var err error
				if kind == "rotated" {
					next, err = m.PatchAuth(t.Context(), a.ID, a.RegistrationEpoch, func(auth *Auth) error { auth.Metadata["access_token"] = "two"; return nil })
				} else {
					next, err = m.Register(t.Context(), current)
				}
				if err != nil {
					t.Fatal(err)
				}
				m.MarkResult(t.Context(), old)
				got, _ := m.GetByID(a.ID)
				if got.Failed != next.Failed || got.ModelStates[model].Unavailable {
					t.Fatal("old registration or credential changed the replacement")
				}
				old = bindResultAuth(old, next)
			}
			m.MarkResult(t.Context(), old)
			got, _ := m.GetByID(a.ID)
			if got.ModelStates[model].LastError == nil || got.ModelStates[model].LastError.HTTPStatus != 429 {
				t.Fatal("incorrectly suppressed an independent 429")
			}
		})
	}
}

func TestRecoveryOrderStreamFailurePreservesAffinity(t *testing.T) {
	m, a := recoveryFixture(t)
	affinity := NewSessionAffinitySelector(&RoundRobinSelector{})
	t.Cleanup(affinity.Stop)
	m.SetSelector(affinity)
	const model = "gpt-5"
	ctx := t.Context()
	late := Result{AuthID: a.ID, Provider: a.Provider, Model: model, AttemptStartedAt: time.Now().Add(-time.Minute)}
	late.Options.Headers = http.Header{"X-Session-Id": {"session"}}
	tail := make(chan cliproxyexecutor.StreamChunk, 1)
	stream := m.wrapStreamResult(ctx, a, late, nil, cliproxyexecutor.StreamChunk{Payload: []byte("first")}, tail, OAuthModelAliasResult{}, false, func() {}, cliproxyexecutor.Options{})
	if got := <-stream.Chunks; string(got.Payload) != "first" {
		t.Fatal("missing first chunk")
	}
	m.MarkResult(ctx, recoveryResult(a, model, time.Now(), 429))
	m.MarkResult(ctx, recoveryResult(a, model, time.Now(), 0))
	// An unrelated update and later healthy success must retain the recovery order.
	if _, err := m.PatchAuth(ctx, a.ID, a.RegistrationEpoch, func(auth *Auth) error { auth.Label = "updated"; return nil }); err != nil {
		t.Fatal(err)
	}
	m.MarkResult(ctx, recoveryResult(a, model, time.Now(), 0))
	key := "codex::session::gpt-5"
	affinity.cache.Set(key, a.ID)
	tail <- cliproxyexecutor.StreamChunk{Err: &Error{HTTPStatus: 429, Message: "late limit"}}
	close(tail)
	if got := <-stream.Chunks; statusCodeFromError(got.Err) != 429 {
		t.Fatal("late stream error was not delivered")
	}
	if _, open := <-stream.Chunks; open {
		t.Fatal("unexpected extra data")
	}
	got, _ := m.GetByID(a.ID)
	if got.ModelStates[model].Unavailable || got.Failed != 2 {
		t.Fatal("stream failure changed cooldown or accounting")
	}
	if id, ok := affinity.cache.Get(key); !ok || id != a.ID {
		t.Fatal("late stream failure evicted the recovered session")
	}
}
