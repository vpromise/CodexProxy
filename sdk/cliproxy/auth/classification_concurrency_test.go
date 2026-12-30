package auth

import (
	"sync"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
)

func TestAuthKindConcurrentClaudeMetadataWrite(t *testing.T) {
	a := &Auth{Provider: "claude", Metadata: map[string]any{"access_token": "token", "email": "fixture@example.invalid"}}
	var wg sync.WaitGroup
	wg.Go(func() { claudeauth.StoreMetadataString(&a.Metadata, "account_uuid", "account") })
	kind := a.AuthKind()
	typ, email := a.AccountInfo()
	wg.Wait()
	if kind != AuthKindOAuth || typ != "oauth" || email != "fixture@example.invalid" {
		t.Fatal("classification or account info changed")
	}
}

func TestAuthSourceKindConcurrentFileClassification(t *testing.T) {
	a := &Auth{Attributes: map[string]string{AttributePath: "fixture.json", AttributeAPIKey: "fixture"}}
	var wg sync.WaitGroup
	wg.Go(func() { ApplyFileAuthKind(a, map[string]any{AttributeAuthKind: AuthKindAPIKey}) })
	source := a.AuthSourceKind()
	fileKey := a.IsFileAPIKey()
	wg.Wait()
	if source != AuthSourceFile || !fileKey || a.StaticAPIKey() != "fixture" {
		t.Fatal("file classification changed")
	}
}
