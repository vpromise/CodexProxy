package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeNativeBodyForOneKey(t *testing.T) {
	ex := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Provider: "claude", Attributes: map[string]string{"api_key": "fixture-key", "preserve_native_body": "true"}}
	checkClaudeNativeBody(t, ex, auth, func(ctx context.Context) context.Context { return ctx })
}

func TestClaudeNativeBodyForOAuthPool(t *testing.T) {
	ex, auth, authorize := claudeOAuthPoolFixture(t, true, false)
	checkClaudeNativeBody(t, ex, auth, authorize)
}

func claudeOAuthPoolFixture(t *testing.T, native, callerCache bool) (*ClaudeExecutor, *cliproxyauth.Auth, func(context.Context) context.Context) {
	t.Helper()
	meta := claudeOAuthTestMetadata()
	meta["organization_uuid"] = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	meta["access_token"] = "sk-ant-oat01-fixture"
	auth := &cliproxyauth.Auth{ID: "fixture", Provider: "claude", Metadata: meta}
	cfg := &config.Config{}
	cfg.APIKeys = []string{"fixture-client"}
	cfg.AccessIsolation = config.AccessIsolation{
		Enabled: true,
		Pools: []config.AccountPool{{ID: "native", Name: "Native", Provider: "claude",
			Accounts: []string{cliproxyauth.AccountIdentity(auth)}, PreserveNativeBody: native, CallerManagedCache: callerCache}},
		Keys: []config.ClientKeyBinding{{Key: "fixture-client", Pool: "native"}},
	}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	return NewClaudeExecutor(cfg), auth, func(ctx context.Context) context.Context {
		ctx = manager.NewAccessRequest(cliproxyauth.WithClientIdentity(ctx, "fixture-client", "config-inline"))
		if !cliproxyauth.AccessScopeFromContext(ctx).Allows(auth) {
			t.Fatal("test account is not authorized")
		}
		return ctx
	}
}

func checkClaudeNativeBody(t *testing.T, ex *ClaudeExecutor, auth *cliproxyauth.Auth, authorize func(context.Context) context.Context) {
	t.Helper()
	const model = "claude-fable-5-2"
	second, _ := sjson.SetBytes(buildThinkingHistoryPayload(t, []string{"signed-history"}, "question"), "model", model)
	first, _ := sjson.DeleteBytes(second, "messages.2")
	first, _ = sjson.DeleteBytes(first, "messages.1")
	for _, path := range []string{"execute", "stream", "count"} {
		for _, tc := range []struct{ name, field, control string }{
			{"absent", "", ""},
			{"caller system", "system", `[{"type":"text","text":"Provided by caller."}]`},
			{"default block", "messages.0.content.0.cache_control", `{"type":"ephemeral"}`},
			{"5m", "messages.0.content.0.cache_control", `{"type":"ephemeral","ttl":"5m"}`},
			{"1h", "tools.0.cache_control", `{"type":"ephemeral","ttl":"1h"}`},
			{"automatic", "cache_control", `{"type":"ephemeral"}`},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				for i, body := range [][]byte{first, second} {
					if tc.field != "" {
						body, _ = sjson.SetRawBytes(body, tc.field, []byte(tc.control))
					}
					if path == "count" {
						body, _ = sjson.DeleteBytes(body, "max_tokens")
					}
					if path == "stream" {
						body, _ = sjson.SetBytes(body, "stream", true)
					}
					up := &midSystemUpstream{}
					err := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, cliproxyexecutor.Request{Model: model, Payload: body})
					if err != nil || !up.called {
						t.Fatalf("turn %d: dispatch=%t err=%v", i, up.called, err)
					}
					if !bytes.Equal(up.body, body) {
						t.Fatalf("turn %d: changed native request (system=%t, cache controls=%d)", i, gjson.GetBytes(up.body, "system").Exists(), countCacheControls(up.body))
					}
				}
			})
		}
	}
}

func TestClaudeNativeFinalBodyGuard(t *testing.T) {
	const model = "claude-sonnet-4-6"
	original := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"caller"}],"max_tokens":128}`)
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	for _, path := range []string{"execute", "stream", "count"} {
		t.Run(path, func(t *testing.T) {
			up := &midSystemUpstream{}
			ctx := up.context(t, nil)
			opts := cliproxyexecutor.Options{OriginalRequest: original, SourceFormat: sdktranslator.FormatClaude}
			altered, _ := sjson.SetBytes(original, "metadata.user_id", "inserted")
			req := cliproxyexecutor.Request{Model: model, Payload: altered}
			e := NewClaudeExecutor(cfg)
			var err error
			switch path {
			case "execute":
				_, err = e.Execute(ctx, midSystemAuth(), req, opts)
			case "count":
				_, err = e.CountTokens(ctx, midSystemAuth(), req, opts)
			case "stream":
				opts.Stream = true
				var result *cliproxyexecutor.StreamResult
				result, err = e.ExecuteStream(ctx, midSystemAuth(), req, opts)
				if err == nil {
					for range result.Chunks {
					}
				}
			}
			var conflict *cliproxyauth.Error
			if up.called || !errors.As(err, &conflict) || !conflict.IsRequestScoped() {
				t.Fatalf("altered request dispatch=%t error=%v", up.called, err)
			}
		})
	}
}

func TestClaudeNativeNonStreamSignatureIsFromThisResponse(t *testing.T) {
	const model = "claude-fable-5-2"
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	e := NewClaudeExecutor(cfg)
	req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"claude-fable-5-2","messages":[{"role":"user","content":"question"}],"max_tokens":128}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	for _, signature := range []string{"first", "second", ""} {
		block := `{"type":"text","text":"answer"}`
		if signature != "" {
			block = `{"type":"thinking","thinking":"","signature":"` + signature + `"},` + block
		}
		reply := `{"id":"msg_test","type":"message","model":"claude-fable-5-2","role":"assistant","content":[` + block + `],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":4}}`
		calls := 0
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		res, err := e.Execute(ctx, midSystemAuth(), req, opts)
		if err != nil || calls != 1 || gjson.GetBytes(res.Payload, "content").Raw != gjson.Get(reply, "content").Raw {
			t.Fatalf("response signature changed, calls=%d err=%v", calls, err)
		}
	}
}

func TestClaudeNativeOptInOnlyAppliesToEligibleAPIKeys(t *testing.T) {
	ex := NewClaudeExecutor(&config.Config{})
	for _, tc := range []struct {
		name, key, kind string
		want            bool
	}{
		{"api key", "fixture-key", cliproxyauth.AuthKindAPIKey, true},
		{"missing key", "", cliproxyauth.AuthKindAPIKey, false},
		{"oauth kind", "fixture-key", cliproxyauth.AuthKindOAuth, false},
		{"oauth credential", "sk-ant-oat-fixture", cliproxyauth.AuthKindAPIKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{Attributes: map[string]string{
				"api_key": tc.key, "auth_kind": tc.kind, "preserve_native_body": "true",
			}}
			if ex.useNativeMessages(t.Context(), true, auth) != tc.want || ex.useNativeMessages(t.Context(), false, auth) {
				t.Fatal("incorrect opt-in scope on first-party request")
			}
			const origin = "https://gateway.example"
			req := cliproxyexecutor.Request{}
			if ex.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatClaude, origin) != tc.want ||
				ex.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatOpenAI, origin) {
				t.Fatal("incorrect opt-in scope on custom request")
			}
			delete(auth.Attributes, "preserve_native_body")
			if ex.useNativeMessages(t.Context(), true, auth) {
				t.Fatal("per-key opt-in survived removal")
			}
		})
	}
}

func TestClaudeCallerManagedCachePool(t *testing.T) {
	ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
	const model = "claude-fable-5-2"
	original, _ := sjson.SetBytes(buildThinkingHistoryPayload(t, []string{"signed-history"}, "question"), "model", model)
	for _, tc := range []struct{ name, field, value string }{
		{"absent", "", ""},
		{"message default", "messages.0.content.0.cache_control", `{"type":"ephemeral"}`},
		{"message short", "messages.0.content.0.cache_control", `{"type":"ephemeral","ttl":"5m"}`},
		{"tool long", "tools.0.cache_control", `{"type":"ephemeral","ttl":"1h"}`},
		{"top", "cache_control", `{"type":"ephemeral"}`},
		{"system", "system.0.cache_control", `{"type":"ephemeral","ttl":"5m"}`},
		{"result", "messages.2.content.0.cache_control", `{"type":"ephemeral"}`},
	} {
		for _, path := range []string{"execute", "stream", "count"} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				body, _ := sjson.SetRawBytes(original, "system", []byte(`[{"type":"text","text":"Client instructions."}]`))
				if tc.field != "" {
					body, _ = sjson.SetRawBytes(body, tc.field, []byte(tc.value))
				}
				if path == "count" {
					body, _ = sjson.DeleteBytes(body, "max_tokens")
				}
				up := &midSystemUpstream{}
				ctx := authorize(up.context(t, nil))
				if ex.useNativeMessages(ctx, true, auth) {
					t.Fatal("cache policy unexpectedly enabled native body")
				}
				err := runFinalThinkingExecutor(path, ex, ctx, auth, cliproxyexecutor.Request{Model: model, Payload: body})
				if err != nil || !up.called {
					t.Fatalf("dispatch=%t err=%v", up.called, err)
				}
				var got []string
				forEachClaudeCacheControlBlock(up.body, func(_ string, block gjson.Result) {
					if cc := block.Get("cache_control"); cc.Exists() {
						got = append(got, cc.Raw)
					}
				})
				if (tc.value == "" && len(got) != 0) || (tc.value != "" && (len(got) != 1 || got[0] != tc.value)) {
					t.Fatalf("cache marks: got %v, want %s", got, tc.value)
				}
				if tc.name == "top" && !gjson.GetBytes(up.body, "cache_control").Exists() {
					t.Fatal("automatic caching moved to a block")
				}
			})
		}
	}
}

func TestClaudeCallerCachePrefixStableOnToolContinuation(t *testing.T) {
	ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
	for _, model := range []string{"claude-fable-5-2", "claude-opus-5", "claude-sonnet-5", "claude-opus-5-5", "claude-sonnet-5-5"} {
		for _, field := range []string{"messages.0.content.0.cache_control", "tools.0.cache_control", "system.0.cache_control", "cache_control"} {
			t.Run(model+"/"+field, func(t *testing.T) {
				second, _ := sjson.SetBytes(buildThinkingHistoryPayload(t, []string{"signed-history"}, "question"), "model", model)
				second, _ = sjson.SetRawBytes(second, "system", []byte(`[{"type":"text","text":"Client instructions."}]`))
				second, _ = sjson.SetRawBytes(second, field, []byte(`{"type":"ephemeral"}`))
				first, _ := sjson.DeleteBytes(second, "messages.2")
				first, _ = sjson.DeleteBytes(first, "messages.1")
				for _, path := range []string{"execute", "stream", "count"} {
					for i, body := range [][]byte{first, second} {
						if path == "count" {
							body, _ = sjson.DeleteBytes(body, "max_tokens")
						}
						up := &midSystemUpstream{}
						err := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, cliproxyexecutor.Request{Model: model, Payload: body})
						if err != nil || !up.called {
							t.Fatalf("%s turn %d: %v", path, i, err)
						}
						// This pool still uses upstream accounting metadata. Verify the
						// caller's actual instruction block independently of that metadata.
						system := gjson.GetBytes(up.body, "system").Array()
						if len(system) == 0 || system[len(system)-1].Raw != gjson.GetBytes(first, "system.0").Raw {
							t.Errorf("%s turn %d changed caller system block", path, i)
						}
						for _, k := range []string{"messages.0", "tools", "cache_control"} {
							if gjson.GetBytes(up.body, k).Raw != gjson.GetBytes(first, k).Raw {
								t.Errorf("%s turn %d changed %s", path, i, k)
							}
						}
					}
				}
			})
		}
	}
}

func TestClaudeCountTokensPreservesCallerControls(t *testing.T) {
	// Exercise the normal thinking conversion path with full body passthrough off.
	ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
	for _, model := range []string{"claude-haiku-4-5-20251001", "claude-opus-4-6", "claude-sonnet-4-6"} {
		for _, tc := range []struct{ name, fields string }{
			{"manual", `,"thinking":{"type":"enabled","budget_tokens":1024}`},
			{"zero", `,"thinking":{"type":"enabled","budget_tokens":0}`},
			{"explicit limit", `,"thinking":{"type":"enabled","budget_tokens":1024},"max_tokens":2048`},
			{"plain", ""},
		} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				body := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}]` + tc.fields + `}`)
				up := &midSystemUpstream{}
				req := cliproxyexecutor.Request{Model: model, Payload: body}
				err := runFinalThinkingExecutor("count", ex, authorize(up.context(t, nil)), auth, req)
				if err != nil || !up.called {
					t.Fatalf("dispatch=%t err=%v", up.called, err)
				}
				for _, field := range []string{"max_tokens", "thinking.type", "thinking.budget_tokens"} {
					got, want := gjson.GetBytes(up.body, field).Raw, gjson.GetBytes(body, field).Raw
					if got != want {
						t.Errorf("upstream %s = %q, want %q", field, got, want)
					}
				}
			})
		}
	}
}

func TestClaudeCallerCacheMeteredPrompt(t *testing.T) {
	ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
	for _, model := range []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-4-6"} {
		history, _ := sjson.SetBytes(buildThinkingHistoryPayload(t, []string{"signed-history"}, "question"), "model", model)
		history, _ = sjson.SetBytes(history, "messages.1.content.0.thinking", "")
		history, _ = sjson.SetRawBytes(history, "system", []byte(`[{"type":"text","text":"Client instructions."}]`))
		auto, _ := sjson.SetRawBytes(history, "cache_control", []byte(`{"type":"ephemeral"}`))
		plain, _ := sjson.SetBytes([]byte(`{"messages":[{"role":"user","content":"Reply with OK."}],"max_tokens":48}`), "model", model)
		for _, tc := range []struct {
			name string
			body []byte
		}{{"plain", plain}, {"history", history}, {"automatic", auto}} {
			t.Run(model+"/"+tc.name, func(t *testing.T) {
				for _, path := range []string{"execute", "stream", "count"} {
					body := tc.body
					if path == "count" {
						body, _ = sjson.DeleteBytes(body, "max_tokens")
					}
					up := &midSystemUpstream{}
					err := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, cliproxyexecutor.Request{Model: model, Payload: body})
					if err != nil || !up.called {
						t.Fatalf("%s: dispatch=%t err=%v", path, up.called, err)
					}
					// Compare every model-visible block, including signed history.
					prompt := util.StripClaudeCodeAttributionSystem(up.body)
					for _, key := range []string{"messages", "system", "tools", "cache_control"} {
						if gjson.GetBytes(prompt, key).Raw != gjson.GetBytes(body, key).Raw {
							t.Errorf("%s changed caller %s", path, key)
						}
					}
				}
			})
		}
	}
}

func TestClaudeCallerCacheOnNormalizedToolBlocks(t *testing.T) {
	const model = "claude-opus-5"
	const mark = `{"type":"ephemeral","ttl":"5m"}`
	for _, tc := range []struct{ name, tool, id string }{
		{"plain", "", "toolu_1"},
		{"domain lists", `{"type":"web_search_20250305","name":"web_search","allowed_domains":[]}`, "toolu_1"},
		{"advisor suffix", `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5(high)"}`, "toolu_1"},
		{"tool call ID", "", "tool:1"},
	} {
		for _, path := range []string{"execute", "stream", "count"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				ex, auth, authorize := claudeOAuthPoolFixture(t, false, true)
				body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"Check"},{"role":"assistant","content":[{"type":"tool_use","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","content":"Done"}]}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`)
				if tc.tool != "" {
					body, _ = sjson.SetRawBytes(body, "tools.1", []byte(tc.tool))
				}
				body, _ = sjson.SetBytes(body, "messages.1.content.0.id", tc.id)
				body, _ = sjson.SetBytes(body, "messages.2.content.0.tool_use_id", tc.id)
				if path != "count" {
					body, _ = sjson.SetBytes(body, "max_tokens", 512)
				}
				tool := "tools.0"
				if gjson.GetBytes(body, "tools.1").Exists() {
					tool = "tools.1"
				}
				fields := []string{tool + ".cache_control", "messages.1.content.0.cache_control", "messages.2.content.0.cache_control"}
				for _, k := range fields {
					body, _ = sjson.SetRawBytes(body, k, []byte(mark))
				}
				up := &midSystemUpstream{}
				err := runFinalThinkingExecutor(path, ex, authorize(up.context(t, nil)), auth, cliproxyexecutor.Request{Model: model, Payload: body})
				if err != nil || !up.called {
					t.Fatalf("dispatch %v %v", up.called, err)
				}
				for _, k := range fields {
					if gjson.GetBytes(up.body, k).Raw != mark {
						t.Errorf("lost caller breakpoint %s", k)
					}
				}
				if gjson.GetBytes(up.body, "messages.1.content.0.id").String() != gjson.GetBytes(up.body, "messages.2.content.0.tool_use_id").String() {
					t.Error("unpaired tool history")
				}
			})
		}
	}
}

func TestCallerCacheRejectsChangedToolAndExtraMark(t *testing.T) {
	original := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":[],"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Hello"}]}]}`)
	converted := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["example.org"],"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Hello","cache_control":{"type":"ephemeral"}}]}]}`)
	got, err := limitClaudeCallerCache(original, converted)
	if err != nil {
		t.Fatal(err)
	}
	if countCacheControls(got) != 0 || gjson.GetBytes(got, "tools.0.allowed_domains.0").String() != "example.org" {
		t.Error("cache normalization changed tool policy or retained an unrequested breakpoint")
	}
}

func TestClaudeCacheScopeOrder(t *testing.T) {
	const global = `{"type":"ephemeral","scope":"global","ttl":"1h"}`
	const local = `{"type":"ephemeral","ttl":"1h"}`
	start := `{"tools":[{"name":"test","cache_control":` + global + `}],"system":[{"type":"text","text":"a","cache_control":`
	end := `}],"messages":[{"role":"user","content":[{"type":"text","text":"b","cache_control":` + global + `}]}],"cache_control":` + global + `}`
	for _, tc := range []struct {
		label, mark string
		keep        bool
	}{
		{"leading global", global, true}, {"narrower", local, false}, {"null", "null", true}, {"empty", "{}", true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			raw := []byte(start + tc.mark + end)
			got := prepareClaudeCacheControlForUpstream(raw, raw, nil, false, false, false)
			for _, path := range []string{"messages.0.content.0.cache_control", "cache_control"} {
				mark := gjson.GetBytes(got, path)
				if mark.Get("scope").Exists() != tc.keep || mark.Get("ttl").String() != "1h" {
					t.Errorf("%s: %s", path, mark.Raw)
				}
			}
			if gjson.GetBytes(got, "tools.0.cache_control").Raw != global || (tc.keep && !bytes.Equal(raw, got)) {
				t.Errorf("valid prefix changed: %s", got)
			}
		})
	}
}
