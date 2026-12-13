package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeNativeMessagesPreserveCallerToolSchema(t *testing.T) {
	const model = "claude-sonnet-4-6"
	const schema = `{"name":"sleep","input_schema":{"type":"object","properties":{"duration_ms":{"type":"number"}}},"cache_control":{"type":"ephemeral","ttl":"5m"}}`
	req := cliproxyexecutor.Request{
		Model: model, Payload: []byte(`{"model":"` + model + `","max_tokens":128,"messages":[{"role":"user","content":"hello"}],"tools":[` + schema + `]}`),
	}
	headers := http.Header{"User-Agent": {"codex-tui/1"}}
	defaultAuth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "cloak_mode": "never"}}
	for _, tc := range []struct {
		name, wantType string
		native         bool
	}{
		{"native", "number", true},
		{"legacy", "integer", false},
		{"caller-cache", "number", false},
	} {
		cfg := &config.Config{}
		cfg.ClaudeCode.NativeAPICompatibility = tc.native
		defaultExecutor := NewClaudeExecutor(cfg)
		for _, path := range []string{"execute", "stream", "count"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				ctx := upstream.context(t, headers)
				executor, auth := defaultExecutor, defaultAuth
				if tc.name == "caller-cache" {
					var allow func(context.Context) context.Context
					executor, auth, allow = claudeOAuthPoolFixture(t, false, true)
					ctx = allow(ctx)
				}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Headers: headers}
				var err error
				switch path {
				case "execute":
					_, err = executor.Execute(ctx, auth, req, opts)
				case "stream":
					opts.Stream = true
					streamReq := req
					streamReq.Payload, _ = sjson.SetBytes(req.Payload, "stream", true)
					var result *cliproxyexecutor.StreamResult
					result, err = executor.ExecuteStream(ctx, auth, streamReq, opts)
					if err == nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
						}
					}
				case "count":
					_, err = executor.CountTokens(ctx, auth, req, opts)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := gjson.GetBytes(upstream.body, "tools.0.input_schema.properties.duration_ms.type").String(); got != tc.wantType {
					t.Errorf("upstream duration_ms type = %q, want %q", got, tc.wantType)
				}
				if tc.name == "caller-cache" && gjson.GetBytes(upstream.body, "tools.0.cache_control.ttl").String() != "5m" {
					t.Error("caller tool cache control was dropped")
				}
			})
		}
	}
}

func TestOpenAICompatExecutor_NormalizesToolIntegerTypesForCodexUserAgent_NonCodexTarget(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Fatalf("read request body: %v", errRead)
		}
		gotBody = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_1","object":"chat.completion","created":1700000000,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
	auth := &cliproxyauth.Auth{
		Provider: "openai-compatibility",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": server.URL,
		},
	}

	requestPayload := []byte(`{
		"model": "test-model",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "exec_command",
					"parameters": {
						"type": "object",
						"properties": {
							"yield_time_ms": {"type": "number"},
							"timeout_ms": {"type": "number"}
						}
					}
				}
			}
		]
	}`)

	_, errExec := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "test-model",
		Payload: requestPayload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FromString("openai"),
		Headers:      http.Header{"User-Agent": []string{"codex-tui/0.154.0"}},
		Stream:       false,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if got := gjson.GetBytes(gotBody, "tools.0.function.parameters.properties.yield_time_ms.type").String(); got != "integer" {
		t.Fatalf("expected non-Codex executor to normalize yield_time_ms to integer, got: %s (body=%s)", got, string(gotBody))
	}
	if got := gjson.GetBytes(gotBody, "tools.0.function.parameters.properties.timeout_ms.type").String(); got != "integer" {
		t.Fatalf("expected non-Codex executor to normalize timeout_ms to integer, got: %s (body=%s)", got, string(gotBody))
	}
}
