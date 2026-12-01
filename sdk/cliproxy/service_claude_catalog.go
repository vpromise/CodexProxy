package cliproxy

import (
	"context"
	"reflect"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type claudeCatalogSnapshot struct {
	account string
	models  []*ModelInfo
}

func officialClaudeAccount(auth *coreauth.Auth) string {
	for _, field := range []string{"account_uuid", "account_id", "email"} {
		if value, ok := auth.Metadata[field].(string); ok && value != "" {
			return value
		}
	}
	return auth.ID
}

func (s *Service) officialClaudeModels(auth *coreauth.Auth) []*ModelInfo {
	s.claudeCatalogMu.RLock()
	defer s.claudeCatalogMu.RUnlock()
	result := s.claudeCatalogs[auth.ID]
	if result.account != officialClaudeAccount(auth) {
		return nil
	}
	return result.models
}

func (s *Service) runOfficialClaudeCatalog(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		s.refreshOfficialClaudeCatalog(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) refreshOfficialClaudeCatalog(ctx context.Context) {
	cfg := s.modelRegistrationConfig()
	if cfg == nil || !cfg.ClaudeCode.OfficialModelDiscovery || s.coreManager == nil {
		return
	}
	provider := executor.NewClaudeExecutor(cfg)
	for _, auth := range s.coreManager.List() {
		if ctx.Err() != nil {
			return
		}
		if auth.Disabled || !executor.HasOfficialClaudeCatalog(auth) {
			continue
		}
		account := officialClaudeAccount(auth)
		models, err := provider.FetchOfficialModels(ctx, auth)
		if err != nil {
			log.WithField("auth_index", auth.EnsureIndex()).Warnf("Claude official catalog refresh failed: %v", err)
			continue
		}
		latest, ok := s.latestAuthForModelRegistration(auth.ID)
		if !ok || latest.Disabled || !executor.HasOfficialClaudeCatalog(latest) || officialClaudeAccount(latest) != account {
			continue
		}
		s.claudeCatalogMu.Lock()
		previous, exists := s.claudeCatalogs[auth.ID]
		changed := !exists || previous.account != account || !reflect.DeepEqual(previous.models, models)
		if changed {
			if s.claudeCatalogs == nil {
				s.claudeCatalogs = make(map[string]claudeCatalogSnapshot)
			}
			s.claudeCatalogs[auth.ID] = claudeCatalogSnapshot{account: account, models: models}
		}
		s.claudeCatalogMu.Unlock()
		if changed && s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil) {
			log.WithField("auth_index", auth.EnsureIndex()).Infof("Claude official catalog refreshed: %d supported model IDs", len(models))
		}
	}
}
