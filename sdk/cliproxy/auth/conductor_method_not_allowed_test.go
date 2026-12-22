package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

func TestMethodNotAllowedRouting(t *testing.T) {
	for _, tc := range []struct {
		name, provider, action     string
		compat, fallback, cooldown bool
	}{
		{name: "native Codex", provider: "codex"},
		{name: "native Claude", provider: "claude"},
		{name: "compatible pool", provider: "openai-compatibility", compat: true, fallback: true, cooldown: true},
		{name: "named backend", provider: "custom", compat: true, fallback: true, cooldown: true},
		{name: "compatibility marker wins", provider: "codex", compat: true, fallback: true, cooldown: true},
		{name: "plugin", provider: "other", fallback: true, cooldown: true},
		{name: "forced stop", provider: "claude", action: RequestScopedActionStopAndCooldown, cooldown: true},
		{name: "forced fallback", provider: "codex", action: RequestScopedActionContinueAndCooldown, fallback: true, cooldown: true},
		{name: "explicit fallback", provider: "claude", action: RequestScopedActionContinue, fallback: true},
	} {
		for _, mode := range []string{"http", "count", "stream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				const model = "method-test"
				ctx := context.Background()
				hook := &resultCaptureHook{}
				m := NewManager(nil, nil, hook)
				m.SetRetryConfig(2, time.Second, 2)
				cause := customStatusError{code: http.StatusMethodNotAllowed, msg: "unsupported method"}
				failures := map[string]error{"method-a": cause}
				provider := tc.provider
				if tc.compat {
					provider = "openai-compatible-custom"
				}
				exec := &authFallbackExecutor{id: provider, executeErrors: failures, countTokenErrors: failures, streamFirstErrors: failures}
				m.RegisterExecutor(exec)
				reg := registry.GetGlobalRegistry()
				for _, id := range []string{"method-a", "method-b"} {
					a := &Auth{ID: id, Provider: tc.provider, Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}}
					if tc.compat {
						a.Attributes["compat_name"] = "custom"
						a.Attributes["base_url"] = "https://" + id + ".invalid/v1"
					}
					if tc.action != "" {
						a.Metadata = map[string]any{"request_scoped_errors": []internalconfig.RequestScopedErrorRule{{Status: 405, Match: []string{"unsupported method"}, Action: tc.action}}}
					}
					reg.RegisterClient(id, provider, []*registry.ModelInfo{{ID: model}})
					t.Cleanup(func() { reg.UnregisterClient(id) })
					if _, err := m.Register(ctx, a); err != nil {
						t.Fatal(err)
					}
				}
				req := cliproxyexecutor.Request{Model: model}
				providers := []string{provider}
				var err error
				var payload []byte
				if mode == "stream" {
					var stream *cliproxyexecutor.StreamResult
					stream, err = m.ExecuteStream(ctx, providers, req, cliproxyexecutor.Options{Stream: true})
					if stream != nil {
						for chunk := range stream.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
							payload = append(payload, chunk.Payload...)
						}
					}
				} else {
					run := m.Execute
					if mode == "count" {
						run = m.ExecuteCount
					}
					var resp cliproxyexecutor.Response
					resp, err = run(ctx, providers, req, cliproxyexecutor.Options{})
					payload = resp.Payload
				}
				results := hook.Results()
				if tc.fallback {
					if err != nil || string(payload) != "method-b" || len(results) != 2 {
						t.Fatalf("fallback payload=%q err=%v results=%d", payload, err, len(results))
					}
				} else if !errors.Is(err, cause) || statusCodeFromError(err) != 405 || len(results) != 1 {
					t.Fatalf("want original 405 after one attempt, got payload=%q err=%v results=%d", payload, err, len(results))
				}
				first := results[0]
				if first.AuthID != "method-a" || first.Error == nil || first.Error.HTTPStatus != 405 || first.Error.Message != cause.msg {
					t.Fatalf("missing original failure: %+v", first)
				}
				if !tc.cooldown && !first.Error.IsRequestScoped() {
					t.Fatalf("failure not request scoped: %+v", first.Error)
				}
				if tc.action != "" && tc.cooldown && first.Error.Code != ErrorCodeForceCooldown {
					t.Fatalf("lost force cooldown: %+v", first.Error)
				}
				a, _ := m.GetByID("method-a")
				state := a.ModelStates[model]
				cooled := state != nil && state.Unavailable && !state.NextRetryAfter.IsZero()
				if cooled != tc.cooldown || a.Failed != 1 || (!tc.cooldown && (a.Unavailable || !a.NextRetryAfter.IsZero() || reg.IsModelSuspendedForClient(a.ID, model))) {
					t.Fatalf("unexpected state: cooled=%v unavailable=%v failures=%d", cooled, a.Unavailable, a.Failed)
				}
			})
		}
	}
}

func TestMethodNotAllowedFeedback(t *testing.T) {
	for _, tc := range []struct {
		name, provider, code string
		cooldown             bool
	}{
		{"bare", "codex", "", false},
		{"marked", "claude", ErrorCodeRequestScoped, false},
		{"forced", "claude", ErrorCodeForceCooldown, true},
		{"unknown backend", "other", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			ctx := context.Background()
			a := &Auth{ID: "feedback-405", Provider: tc.provider, Status: StatusActive}
			if _, err := m.Register(ctx, a); err != nil {
				t.Fatal(err)
			}
			failure := &Error{HTTPStatus: 405, Code: tc.code}
			m.MarkResult(ctx, Result{AuthID: a.ID, Error: failure})
			got, _ := m.GetByID(a.ID)
			if got.Failed != 1 || got.Unavailable != tc.cooldown || got.NextRetryAfter.IsZero() == tc.cooldown || failure.Code != tc.code {
				t.Fatalf("failed=%d unavailable=%v next=%v code=%q", got.Failed, got.Unavailable, got.NextRetryAfter, failure.Code)
			}
		})
	}
}

type methodHomeDispatcher struct {
	homeExecutionDispatcher
	calls int
}

func (d *methodHomeDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	d.calls++
	id := "method-a"
	if d.calls > 1 {
		id = "method-b"
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: id, Provider: "codex", Status: StatusActive}})
}

func TestHomeMethodNotAllowedStopsDispatch(t *testing.T) {
	for _, mode := range []string{"http", "count", "stream"} {
		t.Run(mode, func(t *testing.T) {
			hook := &resultCaptureHook{}
			m := NewManager(nil, nil, hook)
			m.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
			d := &methodHomeDispatcher{}
			m.PublishHomeDispatch(d, executionregistry.New(), 1)
			failures := map[string]error{"method-a": &Error{HTTPStatus: http.StatusMethodNotAllowed}}
			m.RegisterExecutor(&authFallbackExecutor{id: "codex", executeErrors: failures, countTokenErrors: failures, streamFirstErrors: failures})
			ctx := context.Background()
			req := cliproxyexecutor.Request{Model: "method-test"}
			providers := []string{"codex"}
			var err error
			switch mode {
			case "http":
				_, err = m.Execute(ctx, providers, req, cliproxyexecutor.Options{})
			case "count":
				_, err = m.ExecuteCount(ctx, providers, req, cliproxyexecutor.Options{})
			case "stream":
				var res *cliproxyexecutor.StreamResult
				res, err = m.ExecuteStream(ctx, providers, req, cliproxyexecutor.Options{Stream: true})
				if res != nil {
					for range res.Chunks {
					}
				}
			}
			results := hook.Results()
			if d.calls != 1 || statusCodeFromError(err) != 405 || !isRequestScopedError(err) || len(results) != 1 || !results[0].Error.IsRequestScoped() {
				t.Fatalf("dispatches=%d status=%d scoped=%v feedback=%+v", d.calls, statusCodeFromError(err), isRequestScopedError(err), results)
			}
		})
	}
}
