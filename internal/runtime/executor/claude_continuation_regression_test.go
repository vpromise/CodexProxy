package executor

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestUnknownClaudeThreadIsRequestScopedNotFound(t *testing.T) {
	e := NewClaudeExecutor(&config.Config{})
	body := []byte(`{"thread":{"type":"continue","previous_message_id":"msg_unknown"}}`)
	_, err := e.prepareClaudeThreadBetas(context.Background(), &http.Request{Header: http.Header{}}, &auth.Auth{ID: "fixture"}, core.Request{}, core.Options{}, body, nil, nil, nil, "test", false, nil)
	missing, ok := err.(helps.ClaudeThreadNotFoundError)
	if !ok || missing.StatusCode() != 404 || !missing.IsRequestScoped() {
		t.Fatalf("unknown thread returned %T", err)
	}
}

func TestCurrentDateSharedWithUserPrompt(t *testing.T) {
	now := time.Unix(1780000000, 0)
	reminder := claudeCodeCurrentDateReminder(now.Add(-24 * time.Hour))
	for _, original := range []string{reminder + "  next <task>\n", reminder + reminder + "  next <task>\n"} {
		body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"","cache_control":{"type":"ephemeral","ttl":"1h"},"custom":42}]}]}`)
		body, _ = sjson.SetBytes(body, "messages.0.content.0.text", original)
		got := injectClaudeCodeCurrentDate(body, now)
		blocks := gjson.GetBytes(got, "messages.0.content").Array()
		if len(blocks) != 2 || blocks[1].Get("text").String() != "  next <task>\n" || blocks[1].Get("custom").Int() != 42 || blocks[1].Get("cache_control.ttl").String() != "1h" {
			t.Fatalf("lost user content or metadata: %s", got)
		}
		if claudeBillingFingerprintMessageText(body) != "  next <task>\n" {
			t.Fatal("wrong prompt selection")
		}
	}
}

func TestClaudeDerivedPromptScope(t *testing.T) {
	derive := func(id, session, explicit string) string {
		ctx := helps.WithClaudeSessionID(context.Background(), session)
		_, prompt, _, ok := resolveClaudeContinuityTags(ctx, &auth.Auth{ID: id}, nil, []byte(`{"messages":[{"role":"user","content":"same greeting"}]}`), false, "", explicit)
		if !ok || prompt == "" {
			t.Fatal("missing prompt")
		}
		return prompt
	}
	original := derive("scope-a", "session-1", "")
	if original != derive("scope-a", "session-1", "") || original == derive("scope-b", "session-1", "") || original == derive("scope-a", "session-2", "") {
		t.Fatal("derived prompt must be stable within its credential and session only")
	}
	if derive("scope-b", "session-2", original) != original {
		t.Fatal("caller prompt was replaced")
	}
}

// The PostgreSQL replay verifier compares the signed system prefix. Exercise
// its prompt identity boundary even when the integration database is absent.
func TestClaudeDerivedPromptScopeAcrossNodes(t *testing.T) {
	derive := func(record, account, org, caller, pool, session string) string {
		t.Helper()
		credential := &auth.Auth{ID: record, Provider: "claude", Metadata: map[string]any{"account_uuid": account, "organization_uuid": org}}
		cfg := &config.Config{}
		cfg.APIKeys = []string{caller}
		cfg.AccessIsolation = config.AccessIsolation{Enabled: true,
			Pools: []config.AccountPool{{ID: pool, Provider: "claude", Accounts: []string{auth.AccountIdentity(credential)}}},
			Keys:  []config.ClientKeyBinding{{Key: caller, Pool: pool}},
		}
		m := auth.NewManager(nil, nil, nil)
		m.SetConfig(cfg)
		ctx := m.NewAccessRequest(auth.WithClientIdentity(t.Context(), caller, "config-inline"))
		ctx = helps.WithClaudeSessionID(ctx, session)
		_, prompt, _, ok := resolveClaudeContinuityTags(ctx, credential, nil, []byte(`{"messages":[{"role":"user","content":"same greeting"}]}`), false, "", "")
		if !ok || prompt == "" {
			t.Fatal("missing prompt")
		}
		return prompt
	}
	baseline := derive("record1", "account", "org", "caller", "pool", "session")
	if baseline != derive("record2", "account", "org", "caller", "pool", "session") {
		t.Fatal("local record ID changed the replay prefix")
	}
	for dimension, got := range map[string]string{
		"account":      derive("record1", "other", "org", "caller", "pool", "session"),
		"organization": derive("record1", "account", "other", "caller", "pool", "session"),
		"caller":       derive("record1", "account", "org", "other", "pool", "session"),
		"pool":         derive("record1", "account", "org", "caller", "other", "session"),
		"session":      derive("record1", "account", "org", "caller", "pool", "other"),
	} {
		if got == baseline {
			t.Errorf("prompt shared across %s", dimension)
		}
	}
}
