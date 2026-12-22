package management

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestFileKeyManagement(t *testing.T) {
	const secret = "fixture-static-secret"
	a := &auth.Auth{ID: "sample", Provider: "codex", Attributes: map[string]string{"auth_kind": "apikey", "path": "sample.json", "api_key": secret}, Metadata: map[string]any{"access_token": "previous-oauth"}}
	m := auth.NewManager(nil, nil, nil)
	if _, err := m.Register(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	h := &Handler{authManager: m}
	if tokenValueForAuth(a) != secret {
		t.Error("stale OAuth token won over API key")
	}
	entry := h.buildAuthFileEntry(a)
	raw, err := json.Marshal(entry)
	if err != nil || entry["account_type"] != "api_key" || strings.Contains(string(raw), secret) {
		t.Error("unsafe account summary")
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	h.GetAPIKeyUsage(c)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), secret) {
		t.Error("file secret in usage response")
	}
}
