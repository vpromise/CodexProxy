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
	meta := claudeOAuthTestMetadata()
	meta["organization_uuid"] = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	meta["access_token"] = "sk-ant-oat01-fixture"
	auth := &cliproxyauth.Auth{ID: "fixture", Provider: "claude", Metadata: meta}
	cfg := &config.Config{}
	cfg.APIKeys = []string{"fixture-client"}
	cfg.AccessIsolation = config.AccessIsolation{
		Enabled: true,
		Pools: []config.AccountPool{{ID: "native", Name: "Native", Provider: "claude",
			Accounts: []string{cliproxyauth.AccountIdentity(auth)}, PreserveNativeBody: true}},
		Keys: []config.ClientKeyBinding{{Key: "fixture-client", Pool: "native"}},
	}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	checkClaudeNativeBody(t, NewClaudeExecutor(cfg), auth, func(ctx context.Context) context.Context {
		ctx = manager.NewAccessRequest(cliproxyauth.WithClientIdentity(ctx, "fixture-client", "config-inline"))
		if !cliproxyauth.AccessScopeFromContext(ctx).Allows(auth) {
			t.Fatal("test account is not authorized")
		}
		return ctx
	})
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
