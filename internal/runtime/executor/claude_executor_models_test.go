package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestOfficialClaudeCatalogRejectsIncompleteRefresh(t *testing.T) {
	auth := &cliproxyauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
	for _, body := range []string{`{}`, `{"data":[{"id":"claude-new"}]}`, `{"has_more":false,"data":[{"id":"claude-new"},{}]}`, `{"data":[],"has_more":false} trailing`} {
		called := false
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(transport))
		if models, err := NewClaudeExecutor(nil).FetchOfficialModels(ctx, auth); !called || err == nil || models != nil {
			t.Fatalf("invalid catalog %s: called=%v models=%v err=%v", body, called, models, err)
		}
	}
}
