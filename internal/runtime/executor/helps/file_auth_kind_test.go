package helps

import (
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"testing"
)

func TestFileKeyUsageSource(t *testing.T) {
	const secret = "fixture-static-secret"
	a := &auth.Auth{ID: secret, FileName: secret + ".json", Attributes: map[string]string{"api_key": secret, "path": "sample.json"}, Metadata: map[string]any{"email": secret}}
	if got := resolveUsageSource(a, secret); got == "" || got == secret || got == a.FileName {
		t.Error("unsafe file key usage source")
	}
}
