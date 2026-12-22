package pluginhost

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestFileKeyPluginCallbacks(t *testing.T) {
	const key = "fixture-static-secret"
	data := pluginapi.AuthData{Provider: "codex", StorageJSON: []byte(`{"auth_kind":"api_key"}`), Attributes: map[string]string{"api_key": key}, Label: "test " + key}
	h := &Host{}
	a := h.AuthDataToCoreAuth(data, "sample.json", "sample.json")
	if a.AuthKind() != "apikey" || a.Metadata["auth_kind"] != "api_key" {
		t.Fatal("file kind lost")
	}
	entry := h.buildHostAuthFileEntry(a)
	raw, err := json.Marshal(entry)
	if err != nil || entry == nil || entry.AccountType != "api_key" || strings.Contains(string(raw), key) {
		t.Error("unsafe plugin list entry")
	}
	if _, handled, err := h.RefreshAuth(t.Context(), a); err != nil || !handled {
		t.Error("plugin refresh not short-circuited")
	}
}

func TestFileKeyPluginSavePreservesOverride(t *testing.T) {
	provider := fakeAuthProvider{identifier: "plugin-provider", parseAuth: func(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
		return pluginapi.AuthParseResponse{Handled: true, Auth: pluginapi.AuthData{ID: "plugin-record", Attributes: map[string]string{"auth_kind": "api-key"}}}, nil
	}}
	host := newHostWithRecords(capabilityRecord{id: "auth-plugin", plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{AuthProvider: provider}}})
	host.runtimeConfig = &config.Config{AuthDir: t.TempDir()}
	manager := coreauth.NewManager(nil, nil, nil)
	host.SetAuthManager(manager)
	const raw = `{"type":"plugin-provider","auth_kind":"oauth","extra":"keep"}`
	path, err := host.saveAuthFile(t.Context(), "plugin.json", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := manager.GetByID("plugin-record")
	if !ok || got.AuthKind() != coreauth.AuthKindAPIKey || got.Metadata["auth_kind"] != "oauth" {
		t.Error("plugin override not applied on save")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != raw {
		t.Fatal("save changed original file")
	}
}
