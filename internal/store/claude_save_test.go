package store

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func claudeMetadataRecord() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "claude.json", Metadata: map[string]any{"type": "claude", "access_token": "fixture-token"}}
}

func codexMetadataRecord() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "codex.json", Provider: "codex", Metadata: map[string]any{"type": "codex", "access_token": "fixture-token", "refresh_token": "fixture-refresh"}}
}

func TestObjectStoreRetriesCodexUploadFromMatchingSpool(t *testing.T) {
	checkObjectStoreCredentialSave(t, codexMetadataRecord)
}

func TestObjectStoreRetriesClaudeUploadFromMatchingSpool(t *testing.T) {
	checkObjectStoreCredentialSave(t, claudeMetadataRecord)
}

func checkObjectStoreCredentialSave(t *testing.T, record func() *cliproxyauth.Auth) {
	t.Helper()
	var uploads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(400)
			return
		}
		if uploads.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code></Error>")
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(raw), "fixture-token") {
			t.Errorf("invalid staged credential: %v", err)
		}
		w.Header().Set("ETag", `"fixture"`)
	}))
	defer server.Close()
	store, err := NewObjectTokenStore(ObjectStoreConfig{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "fixture", AccessKey: "test", SecretKey: "test", Region: "us-east-1", LocalRoot: t.TempDir(), PathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Save(t.Context(), record()); err == nil {
		t.Fatal("failed upload reported success")
	}
	if _, err = store.Save(t.Context(), record()); err != nil {
		t.Fatal(err)
	}
	if uploads.Load() != 2 {
		t.Fatalf("upload attempts = %d", uploads.Load())
	}
}

func TestPostgresRetriesCodexUpsertFromMatchingSpool(t *testing.T) {
	checkPostgresCredentialSave(t, codexMetadataRecord)
}

func TestPostgresRetriesClaudeUpsertFromMatchingSpool(t *testing.T) {
	checkPostgresCredentialSave(t, claudeMetadataRecord)
}

func checkPostgresCredentialSave(t *testing.T, record func() *cliproxyauth.Auth) {
	t.Helper()
	dsn := os.Getenv("CPA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set CPA_TEST_POSTGRES_DSN for the database integration test")
	}
	ctx := t.Context()
	store, err := NewPostgresStore(ctx, PostgresStoreConfig{DSN: dsn, SpoolDir: t.TempDir(), Schema: "pg_temp", AuthTable: "claude_retry_fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.db.SetMaxOpenConns(1)
	if _, err = store.Save(ctx, record()); err == nil {
		t.Fatal("missing table reported success")
	}
	if _, err = store.db.ExecContext(ctx, `CREATE TEMP TABLE claude_retry_fixture (id text primary key, content jsonb, created_at timestamptz, updated_at timestamptz)`); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Save(ctx, record()); err != nil {
		t.Fatal(err)
	}
	var value string
	if err = store.db.QueryRowContext(ctx, `SELECT content->>'access_token' FROM pg_temp.claude_retry_fixture WHERE id=$1`, record().ID).Scan(&value); err != nil || value != "fixture-token" {
		t.Fatalf("remote record not restored: %v", err)
	}
}

func TestGitStorePublishesReloadedCodexCredential(t *testing.T) {
	checkGitStoreCredentialSave(t, codexMetadataRecord)
}

func TestGitStorePublishesReloadedClaudeCredential(t *testing.T) {
	checkGitStoreCredentialSave(t, claudeMetadataRecord)
}

func checkGitStoreCredentialSave(t *testing.T, record func() *cliproxyauth.Auth) {
	t.Helper()
	root := t.TempDir()
	remote := setupGitRemoteRepository(t, root, "master", testBranchSpec{name: "master", contents: "test\n"})
	first := NewGitTokenStore(remote, "", "", "")
	first.SetBaseDir(filepath.Join(root, "first", "auths"))
	if _, err := first.Save(context.Background(), record()); err != nil {
		t.Fatal(err)
	}
	second := NewGitTokenStore(remote, "", "", "")
	dir := filepath.Join(root, "second", "auths")
	second.SetBaseDir(dir)
	if err := second.EnsureRepository(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, record().ID))
	if err != nil || !strings.Contains(string(data), "fixture-token") {
		t.Fatalf("remote clone missing credential: %v", err)
	}
}
