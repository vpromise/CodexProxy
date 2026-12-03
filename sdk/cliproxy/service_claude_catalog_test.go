package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

func TestOfficialClaudeCatalogFencesOrganizationChanges(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.OfficialModelDiscovery = true
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	ctx := t.Context()
	auth, err := s.coreManager.Register(ctx, &coreauth.Auth{ID: t.Name(), Provider: "claude", Metadata: map[string]any{
		"account_uuid": "account", "organization_uuid": "first", "access_token": "fixture",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	body := `{"data":[{"id":"claude-one","lifecycle":"active"}],"has_more":false}`
	respond := func(callback func(), status int) context.Context {
		rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
			if _, limited := r.Context().Deadline(); limited {
				t.Error("catalog request unexpectedly has a fixed deadline")
			}
			if callback != nil {
				callback()
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		return context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	}
	s.refreshOfficialClaudeCatalog(respond(nil, http.StatusOK), cfg, auth)
	if models := s.officialClaudeModels(auth); len(models) != 1 || models[0].ID != "claude-one" {
		t.Fatalf("missing successful account catalog: %v", models)
	}
	modelRegistry := registry.GetGlobalRegistry()
	epoch := modelRegistry.ClientRegistrationEpoch(auth.ID)
	body = `{"data":[{"lifecycle":"active", "id":"claude-one"}],"has_more":false}`
	s.refreshOfficialClaudeCatalog(respond(nil, http.StatusOK), cfg, auth)
	if modelRegistry.ClientRegistrationEpoch(auth.ID) != epoch {
		t.Fatal("unchanged refresh reset the registry state")
	}
	s.refreshOfficialClaudeCatalog(respond(nil, http.StatusServiceUnavailable), cfg, auth)
	if models := s.officialClaudeModels(auth); len(models) != 1 {
		t.Fatal("a failed refresh discarded the last successful catalog")
	}
	var changed *coreauth.Auth
	s.refreshOfficialClaudeCatalog(respond(func() {
		update := auth.Clone()
		update.Metadata["organization_uuid"] = "second"
		changed, err = s.coreManager.Update(ctx, update)
		if err != nil {
			t.Fatal(err)
		}
	}, http.StatusOK), cfg, auth)
	if models := s.officialClaudeModels(changed); models != nil {
		t.Fatal("replacement organization inherited prior organization's models")
	}
	s.registerModelsForAuth(ctx, changed)
	s.registerModelsForAuth(ctx, auth)
	if models := modelRegistry.GetModelsForClient(auth.ID); len(models) != 0 {
		t.Fatal("unverified models were routed for the replacement organization")
	}
	s.coreManager.Remove(ctx, changed.ID)
	readded, err := s.coreManager.Register(ctx, auth.Clone())
	if err != nil {
		t.Fatal(err)
	}
	if models := s.officialClaudeModels(readded); models != nil {
		t.Fatal("new registration inherited the removed credential's catalog")
	}
}

func TestOfficialClaudeCatalogRequiresUnambiguousPoolRoute(t *testing.T) {
	cfg := &config.Config{}
	cfg.AccessIsolation.Enabled = true
	account := "claude:fixture"
	cfg.AccessIsolation.Pools = []internalconfig.AccountPool{{
		ID: "one", Provider: "claude", Accounts: []string{account},
		Egress: &internalconfig.PoolEgress{Mode: "direct-ip", SourceIP: "127.0.0.1"},
	}}
	if route, ok := officialClaudeCatalogRoute(cfg, account); !ok || route.SourceIP != "127.0.0.1" {
		t.Fatalf("single pool route = %v, %v", route, ok)
	}
	if _, ok := officialClaudeCatalogRoute(cfg, "other"); ok {
		t.Fatal("unassigned account received a background route")
	}
	second := cfg.AccessIsolation.Pools[0]
	second.ID = "two"
	second.Egress = &internalconfig.PoolEgress{Mode: "direct-ip", SourceIP: "127.0.0.2"}
	cfg.AccessIsolation.Pools = append(cfg.AccessIsolation.Pools, second)
	if _, ok := officialClaudeCatalogRoute(cfg, account); ok {
		t.Fatal("conflicting direct routes were accepted")
	}
	cfg.AccessIsolation.Pools[1].Egress = nil
	if _, ok := officialClaudeCatalogRoute(cfg, account); ok {
		t.Fatal("conflicting inherited and direct routes were accepted")
	}
}

func TestOfficialClaudeCatalogLimitsConcurrentRequests(t *testing.T) {
	cfg := &config.Config{}
	cfg.ClaudeCode.OfficialModelDiscovery = true
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	for i := range 6 {
		id := fmt.Sprintf("%s-%d", t.Name(), i)
		_, err := s.coreManager.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	started, release := make(chan struct{}, 6), make(chan struct{})
	var active atomic.Int32
	rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
		if active.Add(1) > 4 {
			t.Error("more than four catalog requests entered the transport simultaneously")
		}
		defer active.Add(-1)
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
	done := make(chan struct{})
	go func() {
		s.runOfficialClaudeCatalog(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	for range 4 {
		<-started
	}
	for range 2 {
		release <- struct{}{}
		<-started
	}
}
