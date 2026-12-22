package executor

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestFileKeyUsesDeclaredKey(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		a := &auth.Auth{ID: "sample", FileName: "sample.json", Provider: provider, Metadata: map[string]any{"auth_kind": "api-key", "api_key": "static", "access_token": "stale"}}
		if key, _ := codexCreds(a); key != "static" {
			t.Error("codex ignored file key")
		}
		if key, _ := claudeCreds(a); key != "static" {
			t.Error("claude ignored file key")
		}
		cfg := &config.Config{}
		cfg.Home.Enabled = true
		var next *auth.Auth
		var err error
		if provider == "codex" {
			next, err = NewCodexExecutor(cfg).Refresh(t.Context(), a)
		} else {
			next, err = NewClaudeExecutor(cfg).Refresh(t.Context(), a)
		}
		if err != nil || next != a {
			t.Errorf("%s tried to refresh an API key: %v", provider, err)
		}
	}
}
