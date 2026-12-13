package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestClaudeNativeRequestValidatesBeforeNormalization(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-fable-5-2"} {
		for _, path := range []string{"execute", "stream", "count"} {
			for _, tt := range []struct {
				name, fields, apiVersion string
			}{
				{name: "manual budget", fields: `,"thinking":{"type":"enabled","budget_tokens":2048}`},
				{name: "adaptive with manual budget", fields: `,"thinking":{"type":"adaptive","budget_tokens":2048},"output_config":{"effort":"high"}`},
				{name: "non-native thinking type", fields: `,"thinking":{"type":"auto"},"output_config":{"effort":"high"}`},
				{name: "unsupported effort", fields: `,"thinking":{"type":"adaptive"},"output_config":{"effort":"ultra"}`},
				{name: "disabled", fields: `,"thinking":{"type":"disabled"}`},
				{name: "between tools", fields: `,"thinking":{"type":"between_tools"}`},
				{name: "forced tool", fields: `,"tool_choice":{"type":"any"}`},
				{name: "top k", fields: `,"top_k":2`},
				{name: "temperature", fields: `,"temperature":0.2`},
				{name: "top p", fields: `,"top_p":1`},
				{name: "multiple sampling fields", fields: `,"temperature":1,"top_p":0.99`},
				{name: "sampling removed in newer API", fields: `,"temperature":1`, apiVersion: "2026-10-21"},
			} {
				t.Run(model+"/"+path+"/"+tt.name, func(t *testing.T) {
					upstream := &midSystemUpstream{}
					cfg := &config.Config{DisableClaudeCloakMode: true}
					auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-claude-native"}}
					req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"` + model + `","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]` + tt.fields + `}`)}
					headers := make(http.Header)
					if tt.apiVersion != "" {
						headers.Set("Anthropic-Version", tt.apiVersion)
					}
					errRun := runFinalThinkingExecutor(path, NewClaudeExecutor(cfg), upstream.context(t, headers), auth, req)
					assertFinalThinkingRequestError(t, errRun, upstream.called)
				})
			}
		}
	}
}

func TestClaudeNativeMessagesBetaContract(t *testing.T) {
	const model = "claude-opus-5-5"
	const displayBeta = "thinking-display-updates-2026-08-18"
	const safeguardsBeta = "dangerous-tool-use-2026-09-03"
	const compactBeta = "compact-2026-01-12"
	const display = `,"thinking":{"type":"adaptive","display":"updates"}`
	const safeguards = `,"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"permission_mode":"auto"}}]`
	const compaction = `,"context_management":{"edits":[{"type":"compact_20260112"}]}`

	for _, path := range []string{"execute", "stream"} {
		for _, tc := range []struct {
			name, fields, beta, required string
			claudeCode, delegated        bool
		}{
			{name: "missing updates beta", fields: display, required: displayBeta},
			{name: "wrong safeguards beta", fields: safeguards, beta: displayBeta, required: safeguardsBeta},
			{name: "explicit updates beta", fields: display, beta: displayBeta},
			{name: "explicit safeguards beta", fields: safeguards, beta: safeguardsBeta},
			{name: "explicit compaction beta", fields: compaction, beta: compactBeta},
			{name: "no auto compaction beta", fields: compaction},
			{name: "recognized Claude Code retains its profile", fields: display, beta: claudeCodeBeta, claudeCode: true},
			{name: "delegated upstream retains its contract", fields: display, delegated: true},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				auth := midSystemAuth()
				headers := http.Header{}
				if tc.beta != "" {
					headers.Set("Anthropic-Beta", tc.beta)
				}
				req := cliproxyexecutor.Request{
					Model:   model,
					Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":256,"messages":[{"role":"user","content":"Reply OK."}]` + tc.fields + `}`),
				}
				if tc.claudeCode {
					headers = claudeNativeHelperHeaders(tc.beta)
					var err error
					req.Payload, err = sjson.SetBytes(req.Payload, "metadata.user_id", claudeNativeHelperUserID)
					if err != nil {
						t.Fatal(err)
					}
					if !helps.DetectClaudeCodeRequest(headers, req.Payload, false).Confirmed {
						t.Fatal("fixture must be recognized as Claude Code")
					}
				}
				if tc.delegated {
					auth.Attributes["base_url"] = "https://compatible.example.invalid"
				}
				err := runFinalThinkingExecutor(path, NewClaudeExecutor(&config.Config{}), upstream.context(t, headers), auth, req)
				if tc.required != "" {
					assertFinalThinkingRequestError(t, err, upstream.called)
					if !strings.Contains(err.Error(), tc.required) {
						t.Fatalf("missing required beta %q in error: %v", tc.required, err)
					}
					return
				}
				if err != nil || !upstream.called {
					t.Fatalf("request not relayed: dispatched=%v error=%v", upstream.called, err)
				}
				betas := claudeRequestedBetas(strings.Join(helps.HeaderValuesCaseInsensitive(upstream.headers, "Anthropic-Beta"), ","), nil)
				if tc.beta != "" && !betas[tc.beta] {
					t.Fatalf("upstream header lost the explicit %s beta", tc.beta)
				}
				if tc.beta == "" && betas[compactBeta] {
					t.Fatal("upstream header added an unrequested compaction beta")
				}
				if tc.fields == compaction && gjson.GetBytes(upstream.body, "context_management.edits.0.type").String() != "compact_20260112" {
					t.Fatal("upstream request changed the caller's compaction edit")
				}
			})
		}
	}
}

func TestClaudeNativeCachePrewarming(t *testing.T) {
	const model = "claude-opus-5-5"
	const payload = `{"model":"claude-opus-5-5","max_tokens":0,
		"system":[{"type":"text","text":"cached context","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages":[{"role":"user","content":"hi"}]`
	for _, tt := range []struct {
		name, path, fields string
		wantError          bool
	}{
		{name: "prewarm", path: "execute"},
		{name: "explicit stream flag", path: "execute", fields: `,"stream":true`, wantError: true},
		{name: "stream entry point", path: "stream", wantError: true},
		{name: "structured output", path: "execute", fields: `,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}`, wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			cfg := &config.Config{DisableClaudeCloakMode: true}
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-claude-native"}}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload + tt.fields + "}")}
			err := runFinalThinkingExecutor(tt.path, NewClaudeExecutor(cfg), upstream.context(t, nil), auth, req)
			if tt.wantError {
				assertFinalThinkingRequestError(t, err, upstream.called)
				return
			}
			if err != nil || !upstream.called {
				t.Fatalf("valid prewarm request failed: dispatched=%v error=%v", upstream.called, err)
			}
			if got := gjson.GetBytes(upstream.body, "max_tokens"); got.Type != gjson.Number || got.Num != 0 {
				t.Fatalf("max_tokens = %s, want explicit zero", got.Raw)
			}
			if got := gjson.GetBytes(upstream.body, "system.0.cache_control.ttl").String(); got != "1h" {
				t.Fatalf("cache TTL = %q, want 1h", got)
			}
		})
	}
}

func TestClaudeNativeRequestPreservesAPIVersion(t *testing.T) {
	auth := midSystemAuth()
	executor := NewClaudeExecutor(midSystemConfig())
	for _, tt := range []struct {
		version, fields string
	}{
		{version: "2023-06-01", fields: `,"temperature":1`},
		{version: "2023-06-01", fields: `,"top_p":0.99`},
		{version: "2026-10-21"},
	} {
		upstream := &midSystemUpstream{}
		headers := make(http.Header)
		headers.Set("Anthropic-Version", tt.version)
		req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]` + tt.fields + "}")}
		if err := runFinalThinkingExecutor("execute", executor, upstream.context(t, headers), auth, req); err != nil {
			t.Fatalf("valid request for version %s with fields %q failed: %v", tt.version, tt.fields, err)
		}
		if got := helps.HeaderValueCaseInsensitive(upstream.headers, "Anthropic-Version"); got != tt.version {
			t.Errorf("upstream API version = %q, want %q", got, tt.version)
		}
	}
}

func TestClaudeNativeRequestHonorsThinkingSuffix(t *testing.T) {
	const model = "claude-opus-5-5"
	req := cliproxyexecutor.Request{
		Model:   model + "(high)",
		Payload: []byte(`{"model":"claude-opus-5-5(high)","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`),
	}
	auth := midSystemAuth()
	for _, route := range []string{"execute", "stream", "count"} {
		t.Run(route, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			executor := NewClaudeExecutor(&config.Config{DisableClaudeCloakMode: true})
			if err := runFinalThinkingExecutor(route, executor, upstream.context(t, nil), auth, req); err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(upstream.body, "thinking.type").String(); got != "adaptive" {
				t.Errorf("upstream thinking.type = %q, want adaptive from suffix", got)
			}
		})
	}
}

func TestClaudeNativeRequestUsesCredentialAPIVersion(t *testing.T) {
	for _, tt := range []struct {
		incoming, configured, wantVersion string
		wantError                         bool
	}{
		{incoming: "2026-10-21", configured: "2023-06-01", wantVersion: "2023-06-01"},
		{incoming: "2023-06-01", configured: "$X-Configured-Version", wantVersion: "2026-10-21", wantError: true},
	} {
		t.Run(tt.configured, func(t *testing.T) {
			headers := http.Header{"Anthropic-Version": {tt.incoming}, "X-Configured-Version": {tt.wantVersion}}
			upstream := &midSystemUpstream{}
			executor := NewClaudeExecutor(midSystemConfig())
			auth := midSystemAuth()
			auth.Attributes["header:anthropic-version"] = tt.configured
			req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"temperature":1}`)}
			err := runFinalThinkingExecutor("execute", executor, upstream.context(t, headers), auth, req)
			if tt.wantError {
				assertFinalThinkingRequestError(t, err, upstream.called)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := helps.HeaderValueCaseInsensitive(upstream.headers, "Anthropic-Version"); got != tt.wantVersion {
				t.Errorf("upstream API version = %q, want %q", got, tt.wantVersion)
			}
		})
	}
}

func TestClaudeTranslatedRequestKeepsFixedAPIVersion(t *testing.T) {
	const model = "claude-opus-5"
	body := []byte(`{"model":"claude-opus-5","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`)
	upstream := &midSystemUpstream{}
	headers := http.Header{"Anthropic-Version": {"2026-10-21"}}
	executor := NewClaudeExecutor(midSystemConfig())
	req := cliproxyexecutor.Request{Model: model, Payload: body}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}
	if _, err := executor.Execute(upstream.context(t, headers), midSystemAuth(), req, opts); err != nil {
		t.Fatal(err)
	}
	if got := helps.HeaderValueCaseInsensitive(upstream.headers, "Anthropic-Version"); got != "2023-06-01" {
		t.Errorf("translated upstream API version = %q, want fixed CLI version", got)
	}
}

func TestClaudeNativeForcedToolHonorsThinking(t *testing.T) {
	for _, tt := range []struct {
		model, thinking string
		wantError       bool
	}{
		{model: "claude-opus-5", thinking: `{"type":"adaptive"}`},
		{model: "claude-sonnet-4-6", thinking: `{"type":"enabled","budget_tokens":2048}`, wantError: true},
	} {
		for _, route := range []string{"execute", "stream"} {
			t.Run(tt.model+"/"+route, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				executor := NewClaudeExecutor(&config.Config{DisableClaudeCloakMode: true})
				auth := midSystemAuth()
				auth.Attributes["cloak_mode"] = "never"
				req := cliproxyexecutor.Request{Model: tt.model, Payload: []byte(`{"model":"` + tt.model + `","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"},"output_config":{"effort":"high"},"thinking":` + tt.thinking + `}`)}
				err := runFinalThinkingExecutor(route, executor, upstream.context(t, nil), auth, req)
				if tt.wantError {
					assertFinalThinkingRequestError(t, err, upstream.called)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if values := gjson.GetManyBytes(upstream.body, "thinking.type", "output_config.effort"); values[0].String() != "adaptive" || values[1].String() != "high" {
					t.Errorf("upstream adaptive thinking or effort was removed: %s", upstream.body)
				}
			})
		}
	}
}

func TestClaudeNativeRequestValidatesEffectiveModel(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "*"}},
		Params: map[string]any{"model": "claude-opus-4-6"},
	}}}})
	req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)}
	for _, route := range []string{"execute", "stream"} {
		t.Run(route, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			if err := runFinalThinkingExecutor(route, executor, upstream.context(t, nil), midSystemAuth(), req); err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(upstream.body, "model").String(); got != "claude-opus-4-6" {
				t.Errorf("upstream model = %q, want configured override", got)
			}
		})
	}
}

func TestClaudeNativeRequestHonorsPayloadOptionOverride(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: "*"}},
		Params: map[string]any{"tool_choice.type": "auto"},
	}}}})
	req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)}
	for _, route := range []string{"execute", "stream"} {
		t.Run(route, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			if err := runFinalThinkingExecutor(route, executor, upstream.context(t, nil), midSystemAuth(), req); err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(upstream.body, "tool_choice.type").String(); got != "auto" {
				t.Errorf("upstream tool_choice.type = %q, want configured override", got)
			}
		})
	}
}

func TestClaudeNativePrewarmRejectsManualThinkingSuffix(t *testing.T) {
	upstream := &midSystemUpstream{}
	executor := NewClaudeExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "claude-opus-4-6(2048)", Payload: []byte(`{"model":"claude-opus-4-6(2048)","max_tokens":0,"messages":[{"role":"user","content":"warmup"}]}`)}
	err := runFinalThinkingExecutor("execute", executor, upstream.context(t, nil), midSystemAuth(), req)
	assertFinalThinkingRequestError(t, err, upstream.called)
}

func TestClaudeNativeLegacyRejectsConflictingSampling(t *testing.T) {
	upstream := &midSystemUpstream{}
	executor := NewClaudeExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "claude-haiku-4-5-20251001", Payload: []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":128,"messages":[{"role":"user","content":"hi"}],"temperature":0.7,"top_p":0.99}`)}
	auth := midSystemAuth()
	auth.Attributes["cloak_mode"] = "never"
	err := runFinalThinkingExecutor("execute", executor, upstream.context(t, nil), auth, req)
	assertFinalThinkingRequestError(t, err, upstream.called)
}

func TestClaudeNativeLegacyThinkingRejectsIncompatibleOptions(t *testing.T) {
	for _, fields := range []string{
		`"thinking":{"type":"adaptive"},"top_p":0.5`,
		`"thinking":{"type":"adaptive"},"top_k":2`,
		`"thinking":{"type":"disabled","block_binding":{"prefix_mismatch_behavior":"error"}}`,
	} {
		upstream := &midSystemUpstream{}
		executor := NewClaudeExecutor(&config.Config{})
		req := cliproxyexecutor.Request{Model: "claude-sonnet-4-6", Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":4096,"messages":[{"role":"user","content":"hi"}],` + fields + "}")}
		err := runFinalThinkingExecutor("execute", executor, upstream.context(t, nil), midSystemAuth(), req)
		assertFinalThinkingRequestError(t, err, upstream.called)
	}
}

func TestClaudeFinalThinkingAfterPayloadOverride(t *testing.T) {
	for _, path := range []string{"execute", "stream"} {
		for _, tt := range []struct {
			name        string
			initial     string
			initialMode string
			model       string
			mode        string
			bound       *registry.ModelInfo
			wantError   bool
			customBase  bool
		}{
			{name: "sonnet disabled", initial: "claude-sonnet-5", model: "claude-sonnet-5-5", mode: "disabled", wantError: true},
			{name: "opus always on", initial: "claude-sonnet-5", model: "claude-opus-5-5", mode: "disabled", wantError: true},
			{name: "fable manual thinking", initial: "claude-sonnet-5", model: "claude-fable-5-1", mode: "enabled", wantError: true},
			{name: "valid between tools", initial: "claude-sonnet-5", model: "claude-sonnet-5-5", mode: "between_tools"},
			{name: "unknown model", initial: "claude-sonnet-5", model: "claude-custom-final", mode: "disabled"},
			{name: "future native between tools", initial: "claude-sonnet-5-50", model: "claude-sonnet-5-50", mode: "between_tools", bound: &registry.ModelInfo{ID: "claude-sonnet-5-50", Type: "claude"}},
			{name: "selected user defined", initial: "claude-sonnet-5-5", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-sonnet-5-5", Type: "claude", UserDefined: true}},
			{name: "selected user defined suffix", initial: "claude-sonnet-5-5", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-sonnet-5-5(none)", Type: "claude", UserDefined: true}},
			{name: "selected native suffix", initial: "claude-sonnet-5-5", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-sonnet-5-5(none)", Type: "claude"}, wantError: true},
			{name: "selected compat", initial: "claude-sonnet-5-5", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-sonnet-5-5", Type: "claude", IsCompat: true}},
			{name: "initial compat disabled", initial: "claude-opus-5-5", initialMode: "disabled", model: "claude-opus-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-opus-5-5", Type: "claude", IsCompat: true, Thinking: &registry.ThinkingSupport{ZeroAllowed: true, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}}}},
			{name: "initial compat between tools", initial: "claude-haiku-5-5", initialMode: "between_tools", model: "claude-haiku-5-5", mode: "between_tools", bound: &registry.ModelInfo{ID: "claude-haiku-5-5", Type: "claude", IsCompat: true, Thinking: &registry.ThinkingSupport{ZeroAllowed: true, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}}}},
			{name: "selected compat metadata only", initial: "claude-sonnet-5-5", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{IsCompat: true}},
			{name: "stale user defined binding", initial: "claude-custom-initial", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-custom-initial", Type: "claude", UserDefined: true}, wantError: true},
			{name: "stale compat binding", initial: "claude-custom-initial", model: "claude-opus-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-custom-initial", Type: "claude", IsCompat: true}, wantError: true},
			{name: "stale compat metadata only", initial: "claude-custom-initial", model: "claude-opus-5-5", mode: "disabled", bound: &registry.ModelInfo{IsCompat: true}, wantError: true},
			{name: "custom origin contract", initial: "claude-sonnet-5", model: "claude-sonnet-5-5", mode: "disabled", customBase: true},
		} {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"model": tt.model, "thinking": map[string]any{"type": tt.mode}},
				}}}}
				auth := &cliproxyauth.Auth{ID: "final-thinking-fixture", Provider: "claude", Attributes: map[string]string{"api_key": "synthetic-final-thinking", "cloak_mode": "never"}}
				if tt.customBase {
					auth.Attributes["base_url"] = "https://compatible.example.invalid"
				}
				req := cliproxyexecutor.Request{Model: tt.initial, Payload: []byte(`{"model":"` + tt.initial + `","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`)}
				if tt.initialMode != "" {
					req.Payload, _ = sjson.SetBytes(req.Payload, "thinking.type", tt.initialMode)
				}
				if tt.bound != nil {
					req.Metadata = map[string]any{claudeReplayResolvedModelInfoKey: tt.bound}
				}
				errRun := runFinalThinkingExecutor(path, NewClaudeExecutor(cfg), upstream.context(t, nil), auth, req)
				if tt.wantError {
					assertFinalThinkingRequestError(t, errRun, upstream.called)
					return
				}
				if errRun != nil || !upstream.called {
					t.Fatalf("allowed request failed: dispatched=%v error=%v", upstream.called, errRun)
				}
				if got := gjson.GetBytes(upstream.body, "thinking.type").String(); got != tt.mode {
					t.Fatalf("final validator rewrote thinking.type=%q, want %q", got, tt.mode)
				}
			})
		}
	}
}

func TestClaudeFinalThinkingCountTokens(t *testing.T) {
	for _, tt := range []struct {
		name      string
		model     string
		mode      string
		bound     *registry.ModelInfo
		wantError bool
	}{
		{name: "valid between tools", model: "claude-sonnet-5-5", mode: "between_tools"},
		{name: "unknown model", model: "claude-custom-count", mode: "disabled"},
		{name: "selected user defined", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-sonnet-5-5", UserDefined: true}},
		{name: "stale binding cannot skip final model", model: "claude-sonnet-5-5", mode: "disabled", bound: &registry.ModelInfo{ID: "claude-old-count", UserDefined: true}, wantError: true},
		{name: "always on rejects none", model: "claude-opus-5-5", mode: "disabled", wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &midSystemUpstream{}
			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "synthetic-final-count", "cloak_mode": "never"}}
			req := cliproxyexecutor.Request{Model: tt.model, Payload: []byte(`{"model":"` + tt.model + `","thinking":{"type":"` + tt.mode + `"},"messages":[{"role":"user","content":"hi"}]}`)}
			if tt.bound != nil {
				req.Metadata = map[string]any{claudeReplayResolvedModelInfoKey: tt.bound}
			}
			errRun := runFinalThinkingExecutor("count", NewClaudeExecutor(&config.Config{}), upstream.context(t, nil), auth, req)
			if tt.wantError {
				assertFinalThinkingRequestError(t, errRun, upstream.called)
				return
			}
			if errRun != nil || !upstream.called {
				t.Fatalf("allowed count request failed: dispatched=%v error=%v", upstream.called, errRun)
			}
		})
	}
}

func runFinalThinkingExecutor(path string, executor *ClaudeExecutor, ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request) error {
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}
	switch path {
	case "count":
		_, err := executor.CountTokens(ctx, auth, req, opts)
		return err
	case "stream":
		opts.OriginalRequest = req.Payload
		req.Payload, _ = sjson.SetBytes(req.Payload, "stream", true)
		opts.Stream = true
		result, err := executor.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			return err
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return chunk.Err
			}
		}
		return nil
	default:
		_, err := executor.Execute(ctx, auth, req, opts)
		return err
	}
}

func assertFinalThinkingRequestError(t *testing.T, err error, dispatched bool) {
	t.Helper()
	var status interface{ StatusCode() int }
	var scoped interface{ IsRequestScoped() bool }
	if !errors.As(err, &status) || status.StatusCode() != 400 || !errors.As(err, &scoped) || !scoped.IsRequestScoped() {
		t.Fatalf("expected request-scoped 400, got %v", err)
	}
	if dispatched {
		t.Fatal("invalid final thinking request reached the upstream transport")
	}
}

func TestClaudeNativeValidationInputsReachUpstream(t *testing.T) {
	const ordinary = `{"model":"claude-sonnet-4-6","max_tokens":2048,"messages":[{"role":"user","content":"hello"}]}`
	const history = `[{"role":"user","content":"hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"prior"},{"type":"text","text":"answer"}]},{"role":"user","content":"continue"}]`
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key": "fixture-claude-native", "cloak_mode": "always", "cloak_strict_mode": "true",
	}}
	executor := NewClaudeExecutor(cfg)
	for _, path := range []string{"execute", "stream", "count"} {
		for _, name := range []string{"ordinary", "explicit cache", "default display", "summarized display", "haiku default display", "haiku summarized display", "unknown beta", "missing max_tokens", "zero budget", "invalid signature", "empty signature", "missing signature"} {
			t.Run(path+"/"+name, func(t *testing.T) {
				payload, _ := sjson.SetBytes([]byte(ordinary), "system", "caller-owned instructions")
				headers := make(http.Header)
				switch name {
				case "ordinary":
					payload, _ = sjson.SetBytes(payload, "messages.0.content", strings.Repeat("one-off request ", 8192))
				case "explicit cache":
					payload, _ = sjson.SetRawBytes(payload, "cache_control", []byte(`{"type":"ephemeral","ttl":"1h"}`))
				case "default display", "summarized display", "haiku default display", "haiku summarized display":
					if strings.HasPrefix(name, "haiku") {
						payload, _ = sjson.SetBytes(payload, "model", "claude-haiku-4-5-20251001")
					}
					payload, _ = sjson.SetRawBytes(payload, "thinking", []byte(`{"type":"enabled","budget_tokens":1024}`))
					if strings.HasSuffix(name, "summarized display") {
						payload, _ = sjson.SetBytes(payload, "thinking.display", "summarized")
					}
				case "unknown beta":
					headers.Set("Anthropic-Beta", "fixture-not-a-beta")
				case "missing max_tokens":
					payload, _ = sjson.DeleteBytes(payload, "max_tokens")
				case "zero budget":
					payload, _ = sjson.SetRawBytes(payload, "thinking", []byte(`{"type":"enabled","budget_tokens":0}`))
				case "invalid signature", "empty signature", "missing signature":
					payload, _ = sjson.SetRawBytes(payload, "messages", []byte(history))
					if name != "missing signature" {
						value := ""
						if name == "invalid signature" {
							value = "invalid"
						}
						payload, _ = sjson.SetBytes(payload, "messages.1.content.0.signature", value)
					}
				}

				upstream := &midSystemUpstream{}
				err := runFinalThinkingExecutor(path, executor, upstream.context(t, headers), auth, cliproxyexecutor.Request{Model: gjson.GetBytes(payload, "model").String(), Payload: payload})
				if err != nil || !upstream.called {
					t.Fatalf("dispatch: called=%t err=%v", upstream.called, err)
				}
				if name == "unknown beta" && !strings.Contains(strings.Join(helps.HeaderValuesCaseInsensitive(upstream.headers, "Anthropic-Beta"), ","), "fixture-not-a-beta") {
					t.Error("caller beta missing from request")
				}
				if strings.Contains(strings.Join(helps.HeaderValuesCaseInsensitive(upstream.headers, "Anthropic-Beta"), ","), claudeRedactThinkingBeta) {
					t.Error("sent unrequested thinking redaction")
				}
				for _, field := range []string{"system", "thinking", "cache_control", "messages.1.content.0"} {
					before, after := gjson.GetBytes(payload, field), gjson.GetBytes(upstream.body, field)
					if before.Exists() && before.Raw != after.Raw {
						t.Errorf("upstream %s = %s, want %s", field, after.Raw, before.Raw)
					}
				}
				if name == "missing max_tokens" && gjson.GetBytes(upstream.body, "max_tokens").Exists() {
					t.Error("inserted max_tokens")
				}
				if name == "ordinary" && (countCacheControls(upstream.body) != 0 || gjson.GetBytes(upstream.body, "cache_control").Exists()) {
					t.Error("added unsolicited cache breakpoint")
				}
			})
		}
	}
}

func TestClaudeNativeValidationPreservesUpstreamResponse(t *testing.T) {
	const response = `{ "type": "error", "error": {"type":"invalid_request_error","message":"fixture changes independently of the proxy"}, "request_id": "req_fixture_response" }`
	const thinking = `{"type":"enabled","budget_tokens":0}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || gjson.GetBytes(body, "thinking").Raw != thinking {
			t.Errorf("upstream thinking = %s, read error = %v", gjson.GetBytes(body, "thinking").Raw, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_fixture_response")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		local := req.Clone(req.Context())
		local.URL.Scheme, local.URL.Host = target.Scheme, target.Host
		return server.Client().Transport.RoundTrip(local)
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	exec := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-native-key"}}
	for _, model := range []string{"claude-sonnet-4-6", "claude-opus-5-5"} {
		for _, path := range []string{"execute", "stream", "count"} {
			t.Run(model+"/"+path, func(t *testing.T) {
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"thinking":` + thinking + `}`)}
				err := runFinalThinkingExecutor(path, exec, ctx, auth, req)
				var rejection *cliproxyexecutor.RequestTerminatedError
				if !errors.As(err, &rejection) || rejection.StatusCode() != 400 || string(rejection.ResponseBody()) != response || rejection.ResponseHeaders().Get("Request-Id") != "req_fixture_response" {
					t.Fatalf("upstream validation response changed: %v", err)
				}
			})
		}
	}
}

func TestClaudeNativeZeroBudgetAllowsSuffixAndRejectsPolicyChanges(t *testing.T) {
	const model = "claude-opus-5-5"
	models := []config.PayloadModelRule{{Name: "*"}}
	for _, tc := range []struct {
		name, suffix, wantType string
		payload                config.PayloadConfig
		wantError              bool
	}{
		{name: "model suffix", suffix: "(high)", wantType: "adaptive"},
		{name: "override", payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: models, Params: map[string]any{"thinking": map[string]any{"type": "adaptive"}},
		}}}, wantError: true},
		{name: "filter", payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
			Models: models, Params: []string{"thinking"},
		}}}, wantError: true},
		{name: "invalid override", payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: models, Params: map[string]any{"thinking.budget_tokens": 1024},
		}}}, wantError: true},
	} {
		paths := []string{"execute", "stream"}
		if tc.suffix != "" {
			paths = append(paths, "count")
		}
		for _, path := range paths {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				cfg := &config.Config{Payload: tc.payload}
				cfg.ClaudeCode.NativeAPICompatibility = true
				req := cliproxyexecutor.Request{
					Model: model + tc.suffix, Payload: []byte(`{"model":"` + model + tc.suffix + `","max_tokens":2048,"messages":[{"role":"user","content":"hello"}],"thinking":{"type":"enabled","budget_tokens":0}}`),
				}
				up := &midSystemUpstream{}
				err := runFinalThinkingExecutor(path, NewClaudeExecutor(cfg), up.context(t, nil), midSystemAuth(), req)
				if tc.wantError {
					var conflict *cliproxyauth.Error
					if up.called || !errors.As(err, &conflict) || !conflict.IsRequestScoped() || conflict.StatusCode() != http.StatusInternalServerError {
						t.Fatalf("expected a local policy conflict, dispatched=%t, error=%v", up.called, err)
					}
					return
				}
				if err != nil || !up.called {
					t.Fatalf("dispatched=%t, error=%v", up.called, err)
				}
				thinking := gjson.GetBytes(up.body, "thinking")
				if thinking.Exists() != (tc.wantType != "") || thinking.Get("type").String() != tc.wantType || thinking.Get("budget_tokens").Exists() {
					t.Errorf("upstream thinking = %s, want type %q without a budget", thinking.Raw, tc.wantType)
				}
			})
		}
	}
}

func TestClaudeNativeOAuthPreservesCallerBody(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	executor := NewClaudeExecutor(cfg)
	const model = "claude-sonnet-4-6"
	for _, path := range []string{"execute", "stream", "count"} {
		for _, tc := range []struct {
			name, fields string
		}{
			{name: "no metadata"},
			{name: "caller metadata", fields: `,"metadata":{"user_id":"caller-owned"}`},
			{name: "caller billing block", fields: `,"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=0.0.0; cc_entrypoint=fixture; cch=abcde;"}]`},
		} {
			if path == "count" && tc.name == "caller metadata" {
				continue
			}
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				upstream := &midSystemUpstream{}
				auth := &cliproxyauth.Auth{
					Attributes: map[string]string{"api_key": "sk-ant-oat01-fixture"},
					Metadata:   claudeOAuthTestMetadata(),
				}
				fields := tc.fields
				if path != "count" {
					fields += `,"max_tokens":128`
				}
				body := []byte(`{ "model": "claude-sonnet-4-6", "messages": [{"role":"user","content":"hello"}]` + fields + ` }`)
				want := body
				if path == "stream" {
					want, _ = sjson.SetBytes(body, "stream", true)
				}
				err := runFinalThinkingExecutor(path, executor, upstream.context(t, nil), auth, cliproxyexecutor.Request{Model: model, Payload: body})
				if err != nil || !upstream.called {
					t.Fatalf("dispatch: called=%t err=%v", upstream.called, err)
				}
				if string(upstream.body) != string(want) {
					t.Errorf("upstream request body = %s, want %s", upstream.body, want)
				}
			})
		}
	}
}

func TestClaudeNativePreservesThinkingControlsAndResolvesAdvisorModel(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	ex := NewClaudeExecutor(cfg)
	const model = "claude-sonnet-4-6"
	const payload = `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"disabled"},"output_config":{"effort":"high"},"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-5(high)"}]}`
	for _, path := range []string{"execute", "stream", "count"} {
		t.Run(path, func(t *testing.T) {
			up := &midSystemUpstream{}
			body := []byte(payload)
			if path != "count" {
				body, _ = sjson.SetBytes(body, "max_tokens", 128)
			}
			if err := runFinalThinkingExecutor(path, ex, up.context(t, nil), midSystemAuth(), cliproxyexecutor.Request{Model: model, Payload: body}); err != nil {
				t.Fatal(err)
			}
			for field, want := range map[string]string{
				"thinking.type": "disabled", "output_config.effort": "high", "tools.0.model": "claude-opus-5-5",
			} {
				if got := gjson.GetBytes(up.body, field).String(); got != want {
					t.Errorf("upstream %s = %q, want %q", field, got, want)
				}
			}
		})
	}
}

func TestCustomNativeClaudeMessagesLeavesThinkingDefaultsToUpstream(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	ex := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://messages.example"}}
	const model = "claude-opus-5-5"
	for _, path := range []string{"execute", "stream"} {
		for _, fields := range []string{"", `,"thinking":{"type":"adaptive"}`} {
			body := []byte(`{"model":"claude-opus-5-5","max_tokens":128,"messages":[{"role":"user","content":"hello"}]` + fields + `}`)
			up := &midSystemUpstream{}
			if err := runFinalThinkingExecutor(path, ex, up.context(t, nil), auth, cliproxyexecutor.Request{Model: model, Payload: body}); err != nil {
				t.Fatal(err)
			}
			if got, want := gjson.GetBytes(up.body, "thinking").Raw, gjson.GetBytes(body, "thinking").Raw; got != want {
				t.Errorf("%s: upstream thinking = %q, want %q", path, got, want)
			}
		}
	}
}

func TestClaudeNativeStreamForwardsCurrentUpstreamSignature(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	ex := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{
		Attributes: map[string]string{"api_key": "sk-ant-oat01-fixture"},
		Metadata:   claudeOAuthTestMetadata(),
	}
	const model = "claude-sonnet-4-6"
	const request = `{"model":"claude-sonnet-4-6","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"Use the tool."}]}`
	const continuation = `{"model":"claude-sonnet-4-6","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"Use the tool."},{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"Upstream/Current+A="},{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_fixture","content":"OK"}]}]}`
	const signatureFrame = `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"Upstream/Current+A="}}`
	const stream = "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_fixture\",\"model\":\"claude-sonnet-4-6\",\"content\":[]}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		signatureFrame + "\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	for _, turn := range []struct {
		payload string
		parts   []string
	}{
		{request, []string{"Upstream/Current+A="}},
		{continuation, []string{"Upstream/", "Current+B="}},
		{continuation, nil},
	} {
		var frames []string
		for _, part := range turn.parts {
			frames = append(frames, strings.Replace(signatureFrame, "Upstream/Current+A=", part, 1))
		}
		upstreamStream := strings.Replace(stream, signatureFrame, strings.Join(frames, "\n\n"), 1)
		if len(frames) == 0 {
			upstreamStream = strings.Replace(upstreamStream, `"type":"thinking","thinking":""`, `"type":"text","text":"done"`, 1)
		}
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if got := string(body); got != turn.payload {
				t.Errorf("upstream body = %s, want %s", got, turn.payload)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(upstreamStream)),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		req := cliproxyexecutor.Request{Model: model, Payload: []byte(turn.payload)}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Stream: true}
		result, err := ex.ExecuteStream(ctx, auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		var delivered strings.Builder
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
			delivered.Write(chunk.Payload)
		}
		output := delivered.String()
		if strings.Count(output, `"type":"signature_delta"`) != len(frames) || !strings.Contains(output, `"type":"message_stop"`) {
			t.Fatalf("unexpected signature count or incomplete stream: %s", output)
		}
		for _, frame := range frames {
			_, rest, found := strings.Cut(output, frame)
			if !found {
				t.Fatalf("missing, altered or reordered signature fragment: %s", frame)
			}
			output = rest
		}
	}
}

func TestCustomNativeClaudeMessagesKeepCallerFields(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	e := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://messages.example"}}
	const model = "anthropic/claude-opus-5.5"
	const history = `[{"role":"user","content":"first"},{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"opaque-signed-content"},{"type":"text","text":"ok"}]},{"role":"user","content":"next"}]`
	for _, path := range []string{"execute", "stream"} {
		for _, display := range []string{"omitted", "summarized"} {
			t.Run(path+"/"+display, func(t *testing.T) {
				body := []byte(`{"model":"` + model + `","system":"Caller prompt","messages":` + history + `,"max_tokens":512,"output_config":{"effort":"high"},"thinking":{"type":"adaptive","display":"` + display + `"}}`)
				up := &midSystemUpstream{}
				err := runFinalThinkingExecutor(path, e, up.context(t, nil), auth, cliproxyexecutor.Request{Model: model, Payload: body})
				if err != nil || !up.called {
					t.Fatalf("dispatch=%t error=%v", up.called, err)
				}
				for _, field := range []string{"messages", "thinking", "output_config", "system"} {
					if gjson.GetBytes(up.body, field).Raw != gjson.GetBytes(body, field).Raw {
						t.Errorf("upstream changed %s", field)
					}
				}
				if countCacheControls(up.body) != 0 {
					t.Fatal("added a cache write")
				}
			})
		}
	}
}

func TestCustomNativeClaudeMessagesScope(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	e := NewClaudeExecutor(cfg)
	req := cliproxyexecutor.Request{}
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-native"}}
	if !e.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatClaude, "https://gateway.example") {
		t.Fatal("custom Claude API key did not select the native body contract")
	}
	if e.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatOpenAI, "https://gateway.example") ||
		e.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatClaude, "https://api.anthropic.com") ||
		NewClaudeExecutor(&config.Config{}).customNativeMessages(t.Context(), auth, req, sdktranslator.FormatClaude, "https://gateway.example") {
		t.Fatal("custom body contract selected for an ineligible route")
	}
	auth.Attributes["api_key"] = "sk-ant-oat-fixture"
	if e.customNativeMessages(t.Context(), auth, req, sdktranslator.FormatClaude, "https://gateway.example") {
		t.Fatal("custom API-key policy applied to an OAuth token")
	}
}

func TestCustomNativeClaudeLocalCountControls(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.NativeAPICompatibility = true
	executor := NewClaudeExecutor(cfg)
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://messages.example", "header:Anthropic-Beta": "private-test-beta"}}
	for _, tc := range []struct {
		name, model, beta, thinking string
		reject                      bool
	}{
		{name: "without output limit", model: "anthropic/claude-opus-5.5"},
		{name: "suffix overrides unsupported manual mode", model: "claude-opus-5-5(high)", thinking: `{"type":"enabled","budget_tokens":1024}`},
		{name: "configured private beta", model: "claude-opus-5-5", beta: "private-test-beta"},
		{name: "unknown beta", model: "claude-opus-5-5", beta: "unknown-count-test", reject: true},
		{name: "zero budget", model: "anthropic/claude-sonnet-4.6", thinking: `{"type":"enabled","budget_tokens":0}`, reject: true},
		{name: "valid extended budget", model: "claude-sonnet-4-6", thinking: `{"type":"enabled","budget_tokens":1024}`},
		{name: "version-first deployment rejects manual thinking", model: "anthropic/claude-4.7-opus-20260416", thinking: `{"type":"enabled","budget_tokens":1024}`, reject: true},
		{name: "sonnet 5 rejects manual thinking", model: "claude-sonnet-5", thinking: `{"type":"enabled","budget_tokens":1024}`, reject: true},
		{name: "unsupported manual thinking", model: "anthropic/claude-haiku-5.5", thinking: `{"type":"enabled","budget_tokens":1024}`, reject: true},
		{name: "valid adaptive thinking", model: "claude-haiku-5-5", thinking: `{"type":"adaptive"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			headers.Set("Anthropic-Beta", tc.beta)
			up := &midSystemUpstream{}
			payload, _ := sjson.SetBytes([]byte(`{"messages":[{"role":"user","content":"hello"}]}`), "model", tc.model)
			if tc.thinking != "" {
				payload, _ = sjson.SetRawBytes(payload, "thinking", []byte(tc.thinking))
			}
			err := runFinalThinkingExecutor("count", executor, up.context(t, headers), auth, cliproxyexecutor.Request{Model: tc.model, Payload: payload})
			if tc.reject {
				assertFinalThinkingRequestError(t, err, up.called)
			} else if err != nil || up.called {
				t.Fatalf("local count dispatched=%t, error=%v", up.called, err)
			}
		})
	}
}

func TestClaudeThinkingSuffixPrecedence(t *testing.T) {
	const zero = `,"thinking":{"type":"enabled","budget_tokens":0}`
	for _, mode := range []string{"legacy", "caller-cache", "native"} {
		ex, auth, allow := claudeOAuthPoolFixture(t, mode == "native", mode == "caller-cache")
		for _, tc := range []struct {
			model, controls, kind, budget, effort, display string
		}{
			{"claude-opus-5-5(high)", "", "adaptive", "", "high", ""},
			{"claude-opus-5-5(high)", zero, "adaptive", "", "high", ""},
			{"claude-opus-5-5(high)", `,"thinking":{"type":"enabled","budget_tokens":0,"display":"omitted"}`, "adaptive", "", "high", "omitted"},
			{"claude-opus-4-6(1024)", zero, "enabled", "1024", "", ""},
			{"claude-opus-4-6(auto)", zero, "enabled", "32767", "", ""},
			{"claude-haiku-5-5(0)", zero, "disabled", "", "", ""},
			{"claude-sonnet-5-5(none)", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"}`, "between_tools", "", "", ""},
			{"claude-sonnet-5-5(none)", `,"thinking":{"type":"adaptive"},"output_config":{"effort":"low"}`, "between_tools", "", "low", ""},
			{"claude-haiku-5-5(high)", `,"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}`, "adaptive", "", "high", ""},
			{"claude-opus-5-5", zero, "enabled", "0", "", ""},
			{"claude-opus-5-5(unknown)", zero, "enabled", "0", "", ""},
			{"claude-opus-4-6(1024)", `,"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}`, "reject", "", "", ""},
			{"claude-opus-4-6(none)", `,"thinking":{"type":"adaptive","block_binding":"none"}`, "reject", "", "", ""},
		} {
			for _, path := range []string{"execute", "stream", "count"} {
				t.Run(mode+"/"+tc.model+"/"+path, func(t *testing.T) {
					up := &midSystemUpstream{}
					req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hello"}],"max_tokens":32768` + tc.controls + `}`)}
					err := runFinalThinkingExecutor(path, ex, allow(up.context(t, nil)), auth, req)
					if tc.kind == "reject" {
						assertFinalThinkingRequestError(t, err, up.called)
						return
					}
					if err != nil || !up.called {
						t.Fatalf("dispatch=%v err=%v", up.called, err)
					}
					for field, want := range map[string]string{"thinking.type": tc.kind, "thinking.budget_tokens": tc.budget, "output_config.effort": tc.effort, "thinking.display": tc.display} {
						if got := gjson.GetBytes(up.body, field); got.String() != want || (want == "" && got.Exists()) {
							t.Errorf("%s=%q, want %q", field, got.Raw, want)
						}
					}
				})
			}
		}
	}
}

func TestClaudeThinkingZeroBudgetWithPayloadRule(t *testing.T) {
	for _, path := range []string{"execute", "stream"} {
		t.Run(path, func(t *testing.T) {
			ex, auth, allow := claudeOAuthPoolFixture(t, false, true)
			ex.cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"thinking": map[string]any{"type": "adaptive"}}}}
			req := cliproxyexecutor.Request{Model: "claude-opus-5-5", Payload: []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}],"max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":0}}`)}
			up := &midSystemUpstream{}
			err := runFinalThinkingExecutor(path, ex, allow(up.context(t, nil)), auth, req)
			if err != nil || gjson.GetBytes(up.body, "thinking.type").String() != "adaptive" || gjson.GetBytes(up.body, "thinking.budget_tokens").Exists() {
				t.Fatalf("rule lost, thinking=%s err=%v", gjson.GetBytes(up.body, "thinking"), err)
			}
		})
	}
}

func TestClaudeThinkingRequestedAliasSuffix(t *testing.T) {
	ex, auth, allow := claudeOAuthPoolFixture(t, false, true)
	req := cliproxyexecutor.Request{Model: "claude-opus-5-5(low)", Payload: []byte(`{"model":"alias(high)","max_tokens":2048,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"enabled","budget_tokens":0}}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "alias(high)"}}
	up := &midSystemUpstream{}
	_, err := ex.Execute(allow(up.context(t, nil)), auth, req, opts)
	if err != nil || gjson.GetBytes(up.body, "thinking.type").String() != "adaptive" || gjson.GetBytes(up.body, "output_config.effort").String() != "high" || gjson.GetBytes(up.body, "thinking.budget_tokens").Exists() {
		t.Fatalf("alias suffix lost, thinking=%s effort=%s err=%v", gjson.GetBytes(up.body, "thinking"), gjson.GetBytes(up.body, "output_config.effort"), err)
	}
}

func TestClaudeThinkingForcedToolWithoutSuffix(t *testing.T) {
	// In legacy mode forced tools drop adaptive thinking. Count the exact
	// controls sent on generation, including caller-owned bodies in opted-in pools.
	for _, mode := range []string{"legacy", "caller-cache", "native"} {
		ex, auth, allow := claudeOAuthPoolFixture(t, mode == "native", mode == "caller-cache")
		req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hello"}],"max_tokens":2048,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"tools":[{"name":"read","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`)}
		for _, path := range []string{"execute", "stream", "count"} {
			t.Run(mode+"/"+path, func(t *testing.T) {
				up := &midSystemUpstream{}
				if err := runFinalThinkingExecutor(path, ex, allow(up.context(t, nil)), auth, req); err != nil || !up.called {
					t.Fatalf("dispatch=%v err=%v", up.called, err)
				}
				for _, field := range []string{"thinking.type", "output_config.effort"} {
					want := ""
					if mode != "legacy" {
						want = gjson.GetBytes(req.Payload, field).String()
					}
					if got := gjson.GetBytes(up.body, field).String(); got != want {
						t.Errorf("%s=%q, want %q", field, got, want)
					}
				}
			})
		}
	}
}
