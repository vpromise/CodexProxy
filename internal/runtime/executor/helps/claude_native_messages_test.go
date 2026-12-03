package helps

import (
	"errors"
	"net/http"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCustomNativeClaudeControls(t *testing.T) {
	for _, tc := range []struct {
		name, model, fields, beta, privateBeta, display, message string
	}{
		{name: "explicit omitted default", model: "anthropic/claude-opus-5.5-20260921", fields: `"max_tokens":16`, display: "omitted"},
		{name: "adaptive default", model: "claude-haiku-5-5", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`, display: "omitted"},
		{name: "older model default", model: "claude-opus-4-5", fields: `"max_tokens":16`},
		{name: "other provider", model: "other/claude-opus-5-5", fields: `"max_tokens":16`},
		{name: "custom version", model: "claude-opus-5-5-preview", fields: `"max_tokens":16`},
		{name: "disabled", model: "claude-haiku-5-5", fields: `"max_tokens":16,"thinking":{"type":"disabled"}`},
		{name: "required token limit", model: "claude-sonnet-5-5", fields: `"messages":[]`, message: "max_tokens: Field required"},
		{name: "old model zero manual budget", model: "claude-sonnet-4-6", fields: `"max_tokens":16,"thinking":{"type":"enabled","budget_tokens":0}`, message: "thinking.enabled.budget_tokens: Input should be greater than or equal to 1024"},
		{name: "sonnet 5 adaptive by default", model: "claude-sonnet-5", fields: `"max_tokens":16`, display: "omitted"},
		{name: "opus 5 dated thinking default", model: "anthropic/claude-opus-5-20260723", fields: `"max_tokens":16`, display: "omitted"},
		{name: "opus 4.7 adaptive display", model: "claude-opus-4-7", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`, display: "omitted"},
		{name: "opus 4.8 explicit summary", model: "claude-opus-4-8", fields: `"max_tokens":16,"thinking":{"type":"adaptive","display":"summarized"}`, display: "summarized"},
		{name: "opus 4.8 thinking defaults off", model: "claude-opus-4-8", fields: `"max_tokens":16`},
		{name: "canonical OpenRouter dated model", model: "anthropic/claude-4.7-opus-20260416", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`, display: "omitted"},
		{name: "unrelated version-first deployment", model: "claude-4.7-opus-20260416", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`},
		{name: "fable 5 defaults to adaptive", model: "claude-fable-5", fields: `"max_tokens":16`, display: "omitted"},
		{name: "fable 5.1 pinned", model: "anthropic/claude-fable-5.1-20260813", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`, display: "omitted"},
		{name: "fable 5.2 explicit summary", model: "claude-fable-5-2", fields: `"max_tokens":256,"thinking":{"type":"adaptive","display":"summarized"}`, display: "summarized"},
		{name: "haiku extended display", model: "anthropic/claude-haiku-4.5-20251001", fields: `"max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1024}`, display: "summarized"},
		{name: "sonnet adaptive display", model: "claude-sonnet-4-6", fields: `"max_tokens":2048,"thinking":{"type":"adaptive"}`, display: "summarized"},
		{name: "keep explicit display", model: "claude-sonnet-4-6", fields: `"max_tokens":2048,"thinking":{"type":"adaptive","display":"omitted"}`, display: "omitted"},
		{name: "do not enable old model thinking", model: "claude-haiku-4-5", fields: `"max_tokens":16`},
		{name: "do not normalize unsupported mode", model: "claude-haiku-4-5", fields: `"max_tokens":16,"thinking":{"type":"adaptive"}`},
		{name: "manual budget below minimum", model: "claude-sonnet-4-6", fields: `"max_tokens":2048,"thinking":{"type":"enabled","budget_tokens":1023}`, message: "thinking.enabled.budget_tokens: Input should be greater than or equal to 1024"},
		{name: "known beta", model: "claude-opus-5-5", fields: `"max_tokens":16`, beta: "prompt-caching-2024-07-31,structured-outputs-2025-11-13", display: "omitted"},
		{name: "private beta", model: "claude-opus-5-5", fields: `"max_tokens":16`, beta: "team-beta", privateBeta: "team-beta,other", display: "omitted"},
		{name: "unauthorized beta", model: "claude-opus-5-5", fields: `"max_tokens":16`, beta: "team-beta", message: "Unexpected value(s) `team-beta` for the `anthropic-beta` header. Please consult our documentation at platform.claude.com/docs or try again without the header."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"` + tc.model + `",` + tc.fields + `}`)
			headers := http.Header{"Anthropic-Beta": {tc.beta}}
			rendered, err := PrepareCustomNativeClaudeMessages(body, body, headers, map[string]string{"header:Anthropic-Beta": tc.privateBeta})
			if tc.message != "" {
				var rejected nativeMessagesInputError
				if !errors.As(err, &rejected) || rejected.StatusCode() != 400 || rejected.Error() != tc.message {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil || gjson.GetBytes(rendered, "thinking.display").String() != tc.display {
				t.Fatalf("body %s, error %v", rendered, err)
			}
			if !gjson.GetBytes(body, "thinking").Exists() && tc.display == "" && gjson.GetBytes(rendered, "thinking").Exists() {
				t.Fatal("enabled thinking implicitly on a model that defaults to off")
			}
		})
	}
}

func TestCustomClaudeDiagnosticCredentials(t *testing.T) {
	headers := http.Header{"Authorization": {"Bearer fixture-credential"}}
	if !ClaudeErrorContainsRequestCredential([]byte(`{}`), "fixture-credential", headers) {
		t.Fatal("accepted reflected credential in request ID")
	}
	for _, body := range []string{`{"metadata":{"detail":"see fixture-credential"}}`, `{"metadata":{"fixture-\u0063redential":"value"}}`} {
		if !ClaudeErrorContainsRequestCredential([]byte(body), "", headers) {
			t.Error("accepted reflected credential")
		}
	}
	if ClaudeErrorContainsRequestCredential([]byte(`{"error":{"message":"invalid TTL"},"metadata":{"field":"cache_control"}}`), "", headers) {
		t.Error("suppressed ordinary diagnostic fields")
	}
}
