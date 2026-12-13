package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestOfficialClaudeCatalogRejectsIncompleteRefresh(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
	for _, body := range []string{`{}`, `{"data":[{"id":"claude-new"}]}`, `{"has_more":false,"data":[{"id":"claude-new"},{}]}`, `{"data":[],"has_more":false} trailing`} {
		called := false
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
		if models, err := NewClaudeExecutor(nil).FetchOfficialModels(ctx, auth); !called || err == nil || models != nil {
			t.Fatalf("invalid catalog %s: called=%v models=%v err=%v", body, called, models, err)
		}
	}
}

func TestOfficialClaudeCatalogRegistersVerifiedShortID(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		status := http.StatusOK
		switch r.URL.Path {
		case "/v1/models":
			body = `{"data":[{"id":"claude-haiku-4-5-20251001"},{"id":"claude-sonnet-4-5-20250929"}],"has_more":false}`
		case "/v1/models/claude-haiku-4-5":
			body = `{"id":"claude-haiku-4-5-20251001"}`
		case "/v1/models/claude-sonnet-4-5":
			status = http.StatusNotFound
		default:
			t.Fatalf("unexpected lookup %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
	models, err := NewClaudeExecutor(nil).FetchOfficialModels(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]string{}
	for _, model := range models {
		registered[model.ID] = model.Name
	}
	if len(registered) != 3 || registered["claude-haiku-4-5"] != "claude-haiku-4-5-20251001" ||
		registered["claude-sonnet-4-5-20250929"] == "" || registered["claude-haiku-4-5-20251001"] == "" {
		t.Fatalf("unexpected registered model IDs: %v", registered)
	}
}

func TestOfficialClaudeCatalogPreservesManualThinking(t *testing.T) {
	// A snapshot can still be available upstream after it leaves the embedded catalog.
	ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var data string
		switch r.URL.Path {
		case "/v1/models":
			data = `{"has_more":false,"data":[
				{"id":"claude-opus-4-5-20251101","max_tokens":64000,"capabilities":{"thinking":{"supported":true,"types":{"enabled":{"supported":true},"disabled":{"supported":true},"adaptive":{"supported":false}}}}},
				{"id":"claude-unknown","max_tokens":64000},
				{"id":"claude-no-thinking","max_tokens":64000,"capabilities":{"thinking":{"supported":false}}},
				{"id":"claude-adaptive","max_tokens":64000,"capabilities":{"thinking":{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":true}}}}}
			]}`
		case "/v1/models/claude-opus-4-5":
			data = `{"id":"claude-opus-4-5-20251101"}`
		default:
			t.Fatalf("unexpected lookup %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)), Header: make(http.Header), Request: r}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
	models, err := ex.FetchOfficialModels(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 5 {
		t.Fatalf("expected snapshot, alias and three control models, got %d", len(models))
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", models)
	defer reg.UnregisterClient(auth.ID)
	// A different account can publish the same alias without budget support.
	reg.RegisterClient(t.Name(), "claude", []*registry.ModelInfo{{
		ID: "claude-opus-4-5", Name: "claude-opus-4-5-20251201", Type: "claude",
		OfficialClaudeModel: []byte(`{"id":"claude-opus-4-5-20251201"}`),
	}})
	defer reg.UnregisterClient(t.Name())
	for _, m := range models {
		if m.Name != "claude-opus-4-5-20251101" {
			if m.Thinking != nil {
				t.Errorf("%s acquired unsupported thinking settings", m.ID)
			}
			continue
		}
		for _, path := range []string{"count", "execute", "stream"} {
			t.Run(m.ID+"/"+path, func(t *testing.T) {
				body := []byte(`{"model":"` + m.ID + `","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"enabled","budget_tokens":1024}}`)
				if path != "count" {
					body, _ = sjson.SetBytes(body, "max_tokens", 2048)
				}
				up := &midSystemUpstream{}
				req := cliproxyexecutor.Request{Model: m.ID, Payload: body}
				if errRun := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, req); errRun != nil || !up.called {
					t.Fatalf("dispatch=%t err=%v", up.called, errRun)
				}
				for _, field := range []string{"thinking.type", "thinking.budget_tokens", "max_tokens"} {
					if gjson.GetBytes(body, field).Raw != gjson.GetBytes(up.body, field).Raw {
						t.Errorf("changed %s", field)
					}
				}
			})
		}
	}
}

func TestOfficialClaudeCatalogAppliesAccountFableAccess(t *testing.T) {
	const creditsOff = `{"extra_usage":{"is_enabled":false,"credits_can_pay":"no"},"limits":[{"kind":"weekly_all","scope":null}]}`
	for _, tc := range []struct {
		name, plan, usage      string
		profileStatus          int
		wantFable, wantFable52 bool
	}{
		{"Pro without credits", "claude_pro", creditsOff, 200, false, false},
		{"Pro with credits", "claude_pro", `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`, 200, true, true},
		{"Pro credits cannot pay", "claude_pro", `{"extra_usage":{"is_enabled":true,"credits_can_pay":"no"}}`, 200, false, false},
		{"Pro promotional allowance", "claude_pro", `{"limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable","id":null}}}]}`, 200, true, true},
		{"Model specific allowance", "claude_pro", `{"limits":[{"kind":"weekly_scoped","scope":{"model":{"display_name":"Fable","id":"claude-fable-5-2"}}}]}`, 200, false, true},
		{"Scoped only when credits uncertain", "claude_pro", `{"extra_usage":{"is_enabled":true},"limits":[{"kind":"weekly_scoped","scope":{"model":{"id":"claude-fable-5-2"}}}]}`, 200, false, true},
		{"Ultra", "claude_ultra", "", 200, true, true},
		{"Profile unavailable", "", "", 503, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "api.anthropic.com" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Fatalf("unexpected discovery request: %s %s", r.Method, r.URL)
				}
				status := 200
				var body string
				switch r.URL.Path {
				case "/v1/models":
					body = `{"has_more":false,"data":[{"id":"claude-sonnet-5"},{"id":"claude-fable-5","line":"fable"},{"id":"claude-fable-5-2","line":"fable"}]}`
				case "/api/oauth/profile":
					status = tc.profileStatus
					body = `{"organization":{"organization_type":"` + tc.plan + `"}}`
				case "/api/oauth/usage":
					if tc.usage == "" {
						t.Fatal("unexpected usage lookup")
					}
					body = tc.usage
				default:
					t.Fatalf("unexpected path %s", r.URL.Path)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
			models, err := NewClaudeExecutor(nil).FetchOfficialModels(ctx, auth)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, m := range models {
				got[m.ID] = true
			}
			if !got["claude-sonnet-5"] || got["claude-fable-5"] != tc.wantFable || got["claude-fable-5-2"] != tc.wantFable52 {
				t.Fatalf("catalog = %v", got)
			}
		})
	}
}

func TestOfficialClaudeCatalogRejectsCursorCycle(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
	calls := 0
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 3 {
			t.Fatal("followed a repeated cursor")
		}
		cursor := []string{"a", "b", "a"}[calls-1]
		body := `{"data":[],"has_more":true,"last_id":"` + cursor + `"}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
	if models, err := NewClaudeExecutor(nil).FetchOfficialModels(ctx, auth); err == nil || models != nil || calls != 3 {
		t.Fatalf("invalid pagination: calls=%d models=%d err=%v", calls, len(models), err)
	}
}

func TestClaudeCatalogThinkingModes(t *testing.T) {
	for _, tc := range []struct {
		name, id, capability, suffix, mode, effort string
	}{
		{"hybrid auto", "claude-opus-4-6", `{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":true}}}`, "(auto)", "adaptive", ""},
		{"hybrid dynamic", "claude-sonnet-4-6", `{"supported":true,"types":{"enabled":{"supported":true},"adaptive":{"supported":true}}}`, "(-1)", "adaptive", ""},
		{"adaptive only", "claude-opus-4-7", `{"supported":true,"types":{"enabled":{"supported":false},"adaptive":{"supported":true}}}`, "(1024)", "adaptive", "low"},
		{"incomplete", "claude-opus-4-6", `{"types":{"adaptive":{"supported":true}}}`, "(auto)", "disabled", ""},
		{"inconsistent", "claude-opus-4-6", `{"supported":false,"types":{"adaptive":{"supported":true}}}`, "(auto)", "disabled", ""},
		{"no manual flag", "claude-opus-4-6", `{"supported":true,"types":{"adaptive":{"supported":true}}}`, "(1024)", "disabled", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/v1/models" {
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
				body := `{"has_more":false,"data":[{"id":"` + tc.id + `","max_tokens":64000,"capabilities":{"thinking":` + tc.capability + `}}]}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
			})
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
			models, err := ex.FetchOfficialModels(ctx, auth)
			if err != nil || len(models) != 1 {
				t.Fatalf("catalog size %d err=%v", len(models), err)
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(auth.ID, "claude", models)
			defer reg.UnregisterClient(auth.ID)
			for _, path := range []string{"execute", "stream", "count"} {
				model := tc.id + tc.suffix
				body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]}`)
				want := tc.mode
				if path != "count" {
					body, _ = sjson.SetBytes(body, "max_tokens", 384)
				} else if want == "disabled" {
					want = "enabled"
				}
				up := &midSystemUpstream{}
				req := cliproxyexecutor.Request{Model: model, Payload: body}
				if errRun := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, req); errRun != nil || !up.called {
					t.Fatalf("%s dispatch=%v err=%v", path, up.called, errRun)
				}
				if mode := gjson.GetBytes(up.body, "thinking.type").String(); mode != want {
					t.Errorf("%s mode %q, want %q", path, mode, want)
				}
				if effort := gjson.GetBytes(up.body, "output_config.effort").String(); effort != tc.effort {
					t.Errorf("%s effort %q, want %q", path, effort, tc.effort)
				}
				if want == "adaptive" && gjson.GetBytes(up.body, "thinking.budget_tokens").Exists() {
					t.Errorf("%s has a manual budget", path)
				}
			}
		})
	}
}

func TestClaudeStaticAccountDoesNotBorrowAdaptiveSuffix(t *testing.T) {
	const base = "claude-opus-4-6"
	reg := registry.GetGlobalRegistry()
	key := &cliproxyauth.Auth{ID: t.Name(), Provider: "claude", Attributes: map[string]string{"api_key": "fixture-key"}}
	reg.RegisterClient(key.ID, "claude", registry.GetClaudeModels())
	defer reg.UnregisterClient(key.ID)
	official := registry.LookupStaticModelInfoByChannel(base, "claude")
	official.OfficialClaudeModel = []byte(`{"capabilities":{"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"enabled":{"supported":true}}}}}`)
	reg.RegisterClient("official-"+t.Name(), "claude", []*registry.ModelInfo{official})
	defer reg.UnregisterClient("official-" + t.Name())
	ex := NewClaudeExecutor(nil)
	for _, path := range []string{"execute", "stream", "count"} {
		up := &midSystemUpstream{}
		model := base + "(auto)"
		body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]}`)
		if path != "count" {
			body, _ = sjson.SetBytes(body, "max_tokens", 2048)
		}
		err := runFinalThinkingExecutor(path, ex, up.context(t, nil), key, cliproxyexecutor.Request{Model: model, Payload: body})
		if err != nil || !up.called {
			t.Fatalf("%s dispatch=%v err=%v", path, up.called, err)
		}
		if mode := gjson.GetBytes(up.body, "thinking.type").String(); mode != "enabled" {
			t.Errorf("%s selected another account's mode %q", path, mode)
		}
	}
}
