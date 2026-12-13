package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

func TestOfficialClaudeCatalogFableRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, cfg, auth := fableCatalogFixture(t)
		var catalogs, profiles, usages int
		rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
			status, header, body := http.StatusOK, make(http.Header), ""
			switch r.URL.Path {
			case "/v1/models":
				catalogs++
				body = `{"has_more":false,"data":[{"id":"claude-sonnet-5"},{"id":"claude-fable-5-2"}]}`
			case "/api/oauth/profile":
				profiles++
				body = `{"organization":{"organization_type":"claude_pro"}}`
			case "/api/oauth/usage":
				usages++
				switch usages {
				case 1:
					body = `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`
				case 2:
					status = http.StatusTooManyRequests
					header.Set("Retry-After", "600")
				default:
					body = `{"extra_usage":{"is_enabled":false,"credits_can_pay":"no"}}`
				}
			default:
				t.Fatal(r.URL.Path)
			}
			return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		for minute := 0; minute <= 60; minute++ {
			s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
			models := s.officialClaudeModels(auth)
			want := 2
			if minute >= 40 {
				want = 1
			}
			if len(models) != want || models[len(models)-1].ID != "claude-sonnet-5" {
				t.Fatalf("minute %d: got %d models, want %d including Sonnet", minute, len(models), want)
			}
			time.Sleep(time.Minute)
		}
		if catalogs != 61 || profiles != 1 || usages != 3 {
			t.Fatalf("catalog/profile/usage calls = %d/%d/%d, want 61/1/3", catalogs, profiles, usages)
		}
	})
}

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

func TestOfficialClaudeCatalogFableOwnerAndPartialFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, cfg, auth := fableCatalogFixture(t)
		var err error
		var profiles, usages int
		aliasFails := false
		rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
			status, header, body := http.StatusOK, make(http.Header), ""
			switch r.URL.Path {
			case "/v1/models":
				body = `{"has_more":false,"data":[{"id":"claude-sonnet-5-20251001"},{"id":"claude-fable-5-2"}]}`
			case "/v1/models/claude-sonnet-5":
				status = http.StatusNotFound
				if aliasFails {
					status = http.StatusServiceUnavailable
				}
			case "/api/oauth/profile":
				profiles++
				body = `{"organization":{"organization_type":"claude_pro"}}`
			case "/api/oauth/usage":
				usages++
				if usages == 1 || usages == 3 {
					body = `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`
				} else {
					status = http.StatusTooManyRequests
					header.Set("Retry-After", time.Now().Add(2*time.Hour).UTC().Format(http.TimeFormat))
				}
			default:
				t.Fatal(r.URL.Path)
			}
			return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		check := func(wantModels, wantProfiles, wantUsages int) {
			t.Helper()
			s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
			models := s.officialClaudeModels(auth)
			if len(models) != wantModels || profiles != wantProfiles || usages != wantUsages {
				t.Fatalf("models/profiles/usages = %d/%d/%d, want %d/%d/%d", len(models), profiles, usages, wantModels, wantProfiles, wantUsages)
			}
		}
		check(2, 1, 1)
		aliasFails = true
		time.Sleep(30 * time.Minute)
		check(2, 1, 2)
		time.Sleep(30 * time.Minute)
		check(1, 1, 2)
		aliasFails = false
		check(1, 1, 2)
		update := auth.Clone()
		update.Metadata["organization_uuid"] = "second"
		auth, err = s.coreManager.Update(ctx, update)
		if err != nil {
			t.Fatal(err)
		}
		check(2, 2, 3)
		s.coreManager.Remove(ctx, auth.ID)
		auth, err = s.coreManager.Register(ctx, auth.Clone())
		if err != nil {
			t.Fatal(err)
		}
		check(1, 3, 4)
	})
}

func fableCatalogFixture(t *testing.T) (*Service, *config.Config, *coreauth.Auth) {
	t.Helper()
	cfg := &config.Config{}
	cfg.ClaudeCode.OfficialModelDiscovery = true
	s := &Service{cfg: cfg, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth, err := s.coreManager.Register(t.Context(), &coreauth.Auth{ID: t.Name(), Provider: "claude", Metadata: map[string]any{
		"account_uuid": "account", "organization_uuid": "org", "access_token": "fixture",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	return s, cfg, auth
}

// The catalog worker must keep retiring expired grants even when an unrelated
// alias lookup is stuck, and must not publish stale results when it resumes.
func TestOfficialClaudeCatalogFableBlockedAlias(t *testing.T) {
	for _, statusCode := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, auth := fableCatalogFixture(t)
				blocked, release := make(chan struct{}), make(chan struct{})
				var usage int
				rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
					status, header, body := http.StatusOK, make(http.Header), ""
					switch r.URL.Path {
					case "/v1/models":
						body = `{"has_more":false,"data":[{"id":"claude-sonnet-5-20251001"},{"id":"claude-fable-5-2"}]}`
					case "/api/oauth/profile":
						body = `{"organization":{"organization_type":"claude_pro"}}`
					case "/api/oauth/usage":
						usage++
						if usage == 1 {
							body = `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`
						} else {
							status = statusCode
							header.Set("Retry-After", "7200")
						}
					case "/v1/models/claude-sonnet-5":
						status = 404
						if usage == 2 {
							select {
							case <-blocked:
							default:
								close(blocked)
							}
							select {
							case <-release:
							case <-r.Context().Done():
								return nil, r.Context().Err()
							}
						}
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt)))
				defer cancel()
				go s.runOfficialClaudeCatalog(ctx)
				select {
				case <-blocked:
				case <-time.After(32 * time.Minute):
					t.Fatal("usage was not refreshed")
				}
				check := func(want int) {
					t.Helper()
					synctest.Wait()
					got := s.officialClaudeModels(auth)
					registered := registry.GetGlobalRegistry().GetModelsForClient(auth.ID)
					if len(got) != want || len(registered) != want {
						t.Errorf("catalog=%d registered=%d want=%d", len(got), len(registered), want)
					}
				}
				if statusCode == http.StatusForbidden {
					check(1)
				} else {
					check(2)
				}
				time.Sleep(30 * time.Minute)
				check(1)
				close(release)
				check(1)
			})
		})
	}
}

func TestOfficialClaudeCatalogRetryAcrossReload(t *testing.T) {
	for _, stage := range []string{"models", "alias", "usage", "profile"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, cfg, auth := fableCatalogFixture(t)
				var hits int
				initial := cfg
				job, cancel := context.WithCancel(t.Context())
				defer cancel()
				rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
					status, header, body := http.StatusOK, make(http.Header), ""
					var step string
					switch r.URL.Path {
					case "/v1/models":
						step = "models"
						body = `{"has_more":false,"data":[{"id":"claude-sonnet-5-20251001"},{"id":"claude-fable-5-2"}]}`
					case "/api/oauth/profile":
						step = "profile"
						body = `{"organization":{"organization_type":"claude_pro"}}`
					case "/api/oauth/usage":
						step = "usage"
						body = `{"extra_usage":{"is_enabled":false}}`
					case "/v1/models/claude-sonnet-5":
						step = "alias"
						status = http.StatusNotFound
					default:
						t.Fatal(r.URL.Path)
					}
					if step == stage {
						hits++
						if hits == 1 {
							status = http.StatusTooManyRequests
							header.Set("Retry-After", "600")
							if step == "profile" {
								cancel()
							}
						}
					}
					// Replacing the config invalidates this refresh, even if the
					// account and its upstream rate limit are still the same.
					if hits == 1 && stage != "profile" && (step == "alias" || stage == "models") && s.cfg == initial {
						next := *initial
						s.cfg = &next
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
				s.refreshOfficialClaudeCatalog(context.WithValue(job, "cliproxy.roundtripper", http.RoundTripper(rt)), cfg, auth)
				if s.officialClaudeModels(auth) != nil {
					t.Fatal("published models from stale configuration")
				}
				cfg = s.cfg
				time.Sleep(9 * time.Minute)
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				if hits != 1 {
					t.Fatalf("premature retry of %s after reload: hits=%d", stage, hits)
				}
				if stage == "usage" && len(s.officialClaudeModels(auth)) != 1 {
					t.Fatal("usage backoff blocked unrelated models")
				}
				time.Sleep(time.Minute)
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				if hits != 2 || len(s.officialClaudeModels(auth)) != 1 {
					t.Fatal("refresh did not resume at Retry-After")
				}
			})
		})
	}
}

func TestOfficialClaudeCatalogDiscoveryToggleKeepsRetry(t *testing.T) {
	for _, stage := range []string{"models", "usage"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, cfg, auth := fableCatalogFixture(t)
				var hits int
				rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
					status, header, body := http.StatusOK, make(http.Header), ""
					switch r.URL.Path {
					case "/v1/models":
						body = `{"has_more":false,"data":[{"id":"claude-sonnet-5"},{"id":"claude-fable-5-2"}]}`
					case "/api/oauth/profile":
						body = `{"organization":{"organization_type":"claude_pro"}}`
					case "/api/oauth/usage":
						body = `{"extra_usage":{"is_enabled":false}}`
					default:
						t.Fatal(r.URL.Path)
					}
					if strings.HasSuffix(r.URL.Path, "/"+stage) {
						hits++
						if hits == 1 {
							status = http.StatusTooManyRequests
							header.Set("Retry-After", "7200")
						}
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				off := *cfg
				off.ClaudeCode.OfficialModelDiscovery = false
				s.cfg = &off
				if len(s.dueOfficialClaudeCatalogs(nil)) != 0 || len(s.officialClaudeModels(auth)) != 0 {
					t.Fatal("disabled discovery retained models or scheduled a refresh")
				}
				s.cfg = cfg
				time.Sleep(time.Hour)
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				if hits != 1 {
					t.Fatalf("early retry after toggle: %d", hits)
				}
				time.Sleep(time.Hour)
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				if hits != 2 || len(s.officialClaudeModels(auth)) != 1 {
					t.Fatal("did not resume at the deadline")
				}
			})
		})
	}
}

func TestOfficialClaudeCatalogRevocationAcrossReload(t *testing.T) {
	for _, tc := range []struct {
		status int
		cancel bool
	}{{401, false}, {403, false}, {200, false}, {200, true}, {403, true}, {429, false}} {
		t.Run(fmt.Sprintf("%d/cancel=%t", tc.status, tc.cancel), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, cfg, auth := fableCatalogFixture(t)
				job, cancel := context.WithCancel(t.Context())
				defer cancel()
				var hits int
				rt := claudeThreadServiceRoundTripper(func(r *http.Request) (*http.Response, error) {
					status, header, body := http.StatusOK, make(http.Header), ""
					switch r.URL.Path {
					case "/v1/models":
						body = `{"has_more":false,"data":[{"id":"claude-sonnet-5"},{"id":"claude-fable-5-2-20251001"}]}`
					case "/v1/models/claude-fable-5-2":
						body = `{"id":"claude-fable-5-2-20251001"}`
					case "/api/oauth/profile":
						body = `{"organization":{"organization_type":"claude_pro"}}`
					case "/api/oauth/usage":
						hits++
						body = `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`
						if hits >= 2 {
							status = tc.status
							body = `{"extra_usage":{"is_enabled":false}}`
							if hits == 2 {
								next := *cfg
								s.cfg = &next
								if tc.cancel {
									cancel()
								}
							}
						}
					default:
						t.Fatal(r.URL.Path)
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
				s.refreshOfficialClaudeCatalog(ctx, cfg, auth)
				if len(s.officialClaudeModels(auth)) != 3 {
					t.Fatal("missing initial grant or alias")
				}
				time.Sleep(30 * time.Minute)
				s.refreshOfficialClaudeCatalog(context.WithValue(job, "cliproxy.roundtripper", http.RoundTripper(rt)), cfg, auth)
				want := 1
				if tc.status == 429 {
					want = 3
				}
				check := func() {
					t.Helper()
					for _, models := range [][]*ModelInfo{s.officialClaudeModels(auth), registry.GetGlobalRegistry().GetModelsForClient(auth.ID)} {
						if len(models) != want || (want == 1 && models[0].ID != "claude-sonnet-5") {
							t.Fatalf("got %d models, want %d after reload", len(models), want)
						}
					}
				}
				check()
				time.Sleep(time.Minute)
				s.refreshOfficialClaudeCatalog(ctx, s.cfg, auth)
				check()
				if hits != 2 {
					t.Fatal("lost retry deadline on reload")
				}
			})
		})
	}
}
