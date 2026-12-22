package synthesizer_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/synthesizer"
	store "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type kindParser string

func (p kindParser) ParseAuth(context.Context, pluginapi.AuthParseRequest) (*auth.Auth, bool, error) {
	if p == "" {
		return nil, false, nil
	}
	a := &auth.Auth{Provider: "codex", ID: "sample.json", Attributes: map[string]string{}}
	if p != "inherit" {
		a.Attributes["auth_kind"] = string(p)
	}
	return a, true, nil
}

func TestFileAuthKindLoadAndReload(t *testing.T) {
	for _, tc := range []struct{ name, provider, kind, plugin, want string }{
		{"codex", "codex", "apikey", "", "apikey"},
		{"claude", "claude", "api_key", "", "apikey"},
		{"oauth", "codex", "oauth2", "", "oauth"},
		{"legacy", "claude", "", "", "oauth"},
		{"inherited", "codex", "api-key", "inherit", "apikey"},
		{"override", "codex", "apikey", "oauth", "oauth"},
		{"plugin key", "codex", "oauth", "api_key", "apikey"},
		{"custom plugin kind", "codex", "", "setup_token", "setup_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sample.json")
			raw := []byte(`{"type":"` + tc.provider + `","auth_kind":"` + tc.kind + `","access_token":"fixture"}`)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			parser := kindParser(tc.plugin)
			store.RegisterPluginAuthParser(parser)
			t.Cleanup(func() { store.RegisterPluginAuthParser(nil) })
			s := store.NewFileTokenStore()
			s.SetBaseDir(dir)
			initial, err := s.List(context.Background())
			if err != nil || len(initial) != 1 {
				t.Fatalf("initial load: %v", err)
			}
			cfg := &config.Config{OAuthExcludedModels: map[string][]string{tc.provider: {"oauth-only"}}}
			reloaded, err := synthesizer.SynthesizeAuthFile(&synthesizer.SynthesisContext{AuthDir: dir, Now: time.Now(), Config: cfg, PluginAuthParser: parser}, path, raw)
			if err != nil || len(reloaded) != 1 {
				t.Fatalf("reload: %v", err)
			}
			for _, a := range []*auth.Auth{initial[0], reloaded[0]} {
				got := a.AuthKind()
				if tc.plugin == "setup_token" {
					got = a.Attributes["auth_kind"]
				}
				if got != tc.want {
					t.Errorf("kind=%q want %q", got, tc.want)
				}
				if tc.kind != "" && a.Metadata["auth_kind"] != tc.kind {
					t.Error("lost original auth_kind")
				}
			}
			if tc.want == "apikey" && reloaded[0].Attributes["excluded_models"] != "" {
				t.Error("applied OAuth exclusions to file key")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != string(raw) {
				t.Error("loader rewrote credential")
			}
		})
	}
}
