package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	ex "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

func TestCodexPoolResetAcrossTransports(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, path := range []string{"execute", "count", "bootstrap", "late", "pinned"} {
		t.Run(path, func(t *testing.T) {
			m := NewManager(nil, &FillFirstSelector{}, nil)
			m.SetRetryConfig(0, 0, 0)
			long := 4 * time.Hour
			fail := customStatusError{code: 429, msg: `{"error":{"type":"usage_limit_reached","plan_type":"plus","resets_at":2000000000,"resets_in_seconds":14400}}`, retryAfter: &long}
			reject := func(context.Context, *Auth, ex.Request, ex.Options) (ex.Response, error) { return ex.Response{}, fail }
			exec := &customStreamMockExecutor{identifier: "codex", mockCustomErrorExecutor: mockCustomErrorExecutor{identifier: "codex", executeFn: reject, countFn: reject}, streamFn: func(context.Context, *Auth, ex.Request, ex.Options) (*ex.StreamResult, error) {
				if path == "bootstrap" {
					return nil, fail
				}
				chunks := make(chan ex.StreamChunk, 2)
				chunks <- ex.StreamChunk{Payload: []byte("first")}
				chunks <- ex.StreamChunk{Err: fail}
				close(chunks)
				return &ex.StreamResult{Chunks: chunks}, nil
			}}
			m.RegisterExecutor(exec)
			ctx := context.Background()
			model := "gpt-test-reset-" + path
			for _, id := range []string{"short-" + path, "long-" + path} {
				r := registry.GetGlobalRegistry()
				r.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { r.UnregisterClient(id) })
				if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "fixture-" + id}}); err != nil {
					t.Fatal(err)
				}
			}
			short := 8 * time.Minute
			m.MarkResult(ctx, Result{AuthID: "short-" + path, Provider: "codex", Model: model, RetryAfter: &short, CredentialScope: true, Error: &Error{HTTPStatus: 429, Message: "quota"}})
			req := ex.Request{Model: model}
			opts := ex.Options{}
			var err error
			switch path {
			case "count":
				_, err = m.ExecuteCount(ctx, []string{"codex"}, req, opts)
			case "bootstrap", "late":
				var stream *ex.StreamResult
				stream, err = m.ExecuteStream(ctx, []string{"codex"}, req, opts)
				if err == nil {
					for chunk := range stream.Chunks {
						if chunk.Err != nil {
							err = chunk.Err
						}
					}
				}
			default:
				if path == "pinned" {
					opts.Metadata = map[string]any{ex.PinnedAuthMetadataKey: "long-" + path}
				}
				_, err = m.Execute(ctx, []string{"codex"}, req, opts)
			}
			if err == nil || statusCodeFromError(err) != 429 {
				t.Fatalf("missing quota error: %v", err)
			}
			if path == "pinned" {
				if err.Error() != fail.Error() {
					t.Fatal("used another account's deadline for a pin")
				}
				return
			}
			var h interface{ Headers() http.Header }
			delay := retryAfterFromError(err)
			if delay == nil || *delay > short+time.Second || *delay < short-2*time.Second || gjson.Get(err.Error(), "error.plan_type").String() != "plus" || gjson.Get(err.Error(), "error.resets_in_seconds").Int() != 480 || !errors.As(err, &h) || h.Headers().Get("Retry-After") != "480" {
				t.Fatalf("incorrect terminal reset %s", err)
			}
			a, _ := m.GetByID("long-" + path)
			if blocked, _, next := isAuthBlockedForModel(a, model, time.Now()); !blocked || time.Until(next) < long-time.Minute {
				t.Fatalf("lost long cooldown %v", next)
			}
		})
	}
}

func TestCodexResetScopeAndEnvelopes(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := t.Context()
	m := NewManager(nil, nil, nil)
	model := "gpt-test-reset-boundary"
	reg := registry.GetGlobalRegistry()
	for _, id := range []string{"active", "other", "disabled"} {
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		a := &Auth{ID: id, Provider: "codex", Status: StatusActive, Disabled: id == "disabled"}
		if _, err := m.Register(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	block := func(id string, d time.Duration) {
		m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: model, Error: &Error{HTTPStatus: 429, Message: "quota"}, RetryAfter: &d, CredentialScope: true})
	}
	wrap := func(err error) error { return m.terminalPoolReset(ctx, []string{"codex"}, model, ex.Options{}, err) }
	upstream := customStatusError{code: 429, msg: `{"error":{"type":"usage_limit_reached","resets_in_seconds":600}}`}
	block("active", 10*time.Minute)
	if wrap(upstream) != upstream {
		t.Fatal("available sibling invalidated raw upstream response")
	}
	block("other", 2*time.Minute)
	for _, raw := range []string{`{"type":"usage_limit_reached","resets_in_seconds":600}`, `{"response":{"error":{"code":"usage_limit_reached","resets_in_seconds":600}}}`, `{"body":{"error":{"type":"usage_limit_reached","resets_in_seconds":600}}}`} {
		got := wrap(customStatusError{code: 429, msg: raw})
		if got.Error() != strings.Replace(raw, "600", "120", 1) {
			t.Fatalf("incorrect reset: %s", got)
		}
	}
	frame := wrap(customStatusError{code: 429, msg: `{"type":"error","headers":{"Retry-After":"600","X-Trace":"keep"},"error":{"code":"subscription_sharing_usage_limit_exceeded","headers":{"retry-after":600},"resets_at":2000000000,"resets_in_seconds":600}}`})
	root := gjson.Parse(frame.Error())
	if root.Get("headers.Retry-After").Str != "120" || root.Get("error.headers.retry-after").Type != gjson.Number || root.Get("error.headers.retry-after").Int() != 120 || root.Get("headers.X-Trace").Str != "keep" || root.Get("error.resets_in_seconds").Int() != 120 || root.Get("error.resets_at").Int() > time.Now().Unix()+121 {
		t.Fatalf("inconsistent WebSocket reset: %v", frame)
	}
	for _, e := range []error{NewRequestScopedError(upstream.msg, 429), customStatusError{code: 429, msg: `{"error":{"type":"rate_limit_error","resets_in_seconds":600}}`}} {
		if wrap(e) != e {
			t.Error("unrelated rejection rewritten")
		}
	}
}
