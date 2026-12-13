package cliproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

type claudeCatalogOwner struct {
	account                 string
	epoch                   uint64
	legacyCredentialVersion uint64
}

func officialClaudeOwner(auth *coreauth.Auth) claudeCatalogOwner {
	owner := claudeCatalogOwner{account: coreauth.AccountIdentity(auth), epoch: auth.RegistrationEpoch}
	// Older files can lack a verified organization. Never reuse their catalog
	// across credential edits, even when the file name or email is unchanged.
	if owner.account == "" {
		owner.legacyCredentialVersion = auth.CredentialVersion
	}
	return owner
}

type claudeCatalogSnapshot struct {
	owner   claudeCatalogOwner
	models  []*ModelInfo
	fable   helps.ClaudeFableAccess
	backoff helps.ClaudeCatalogBackoff
}

// Formatting differences in an upstream JSON object must not rebind the
// account and reset its model registration state.
func sameClaudeCatalog(left, right []*ModelInfo) bool {
	if reflect.DeepEqual(left, right) {
		return true
	}
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := *left[i], *right[i]
		rawA, rawB := a.OfficialClaudeModel, b.OfficialClaudeModel
		a.OfficialClaudeModel, b.OfficialClaudeModel = nil, nil
		if !reflect.DeepEqual(a, b) {
			return false
		}
		if bytes.Equal(rawA, rawB) {
			continue
		}
		var first, second any
		decodeA := json.NewDecoder(bytes.NewReader(rawA))
		decodeB := json.NewDecoder(bytes.NewReader(rawB))
		decodeA.UseNumber()
		decodeB.UseNumber()
		if decodeA.Decode(&first) != nil || decodeB.Decode(&second) != nil || !reflect.DeepEqual(first, second) {
			return false
		}
	}
	return true
}

func (s *Service) officialClaudeModels(auth *coreauth.Auth) []*ModelInfo {
	s.claudeCatalogMu.RLock()
	defer s.claudeCatalogMu.RUnlock()
	snapshot, ok := s.claudeCatalogs[auth.ID]
	if !ok || snapshot.owner != officialClaudeOwner(auth) {
		return nil
	}
	return snapshot.unexpiredModels(time.Now())
}

// Use the canonical name so a short alias expires with the snapshot it selects.
func (c claudeCatalogSnapshot) unexpiredModels(now time.Time) []*ModelInfo {
	deadline := c.fable.Expiry()
	if deadline.IsZero() || now.Before(deadline) {
		return c.models
	}
	return slices.DeleteFunc(slices.Clone(c.models), func(model *ModelInfo) bool {
		return c.fable.LostAccess(c.fable, model.Name)
	})
}

// Catalog requests can block independently of their registration's lifetime.
// Retire expired models even if a worker is stuck or has no eligible route.
func (s *Service) expireClaudeCatalogGrants(ctx context.Context) time.Duration {
	now := time.Now()
	next := now.Add(time.Minute)
	var changed []string
	s.claudeCatalogMu.Lock()
	for id, snapshot := range s.claudeCatalogs {
		deadline := snapshot.fable.Expiry()
		if deadline.IsZero() {
			continue
		}
		if now.Before(deadline) {
			if deadline.Before(next) {
				next = deadline
			}
			continue
		}
		models := snapshot.unexpiredModels(now)
		if len(models) != len(snapshot.models) {
			snapshot.models = models
			s.claudeCatalogs[id] = snapshot
			changed = append(changed, id)
		}
	}
	s.claudeCatalogMu.Unlock()
	for _, id := range changed {
		if auth, ok := s.latestAuthForModelRegistration(id); ok && !auth.Disabled && executor.HasOfficialClaudeCatalog(auth) {
			s.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
		}
	}
	return time.Until(next)
}

// A background operation has no caller pool. Use a route only if every
// eligible pool agrees on it. Inherit and an explicit route are distinct.
func officialClaudeCatalogRoute(cfg *config.Config, account string) (proxyutil.Egress, bool) {
	if !cfg.AccessIsolation.Enabled {
		return proxyutil.Egress{}, true
	}
	var route proxyutil.Egress
	found := false
	for _, pool := range cfg.AccessIsolation.Pools {
		if pool.Provider != "claude" || !slices.Contains(pool.Accounts, account) {
			continue
		}
		var source string
		if pool.Egress != nil {
			if pool.Egress.Validate() != nil {
				return proxyutil.Egress{}, false
			}
			source = pool.Egress.SourceIP
		}
		if found && source != route.SourceIP {
			return proxyutil.Egress{}, false
		}
		// A fixed account scope keeps maintenance connections separate from caller pools.
		route = proxyutil.Egress{Scope: account, SourceIP: source}
		found = true
	}
	return route, found
}

type officialClaudeRefresh struct {
	cfg    *config.Config
	auth   *coreauth.Auth
	route  proxyutil.Egress
	cancel context.CancelFunc
}

// A slow account must not stall the queue. The service context controls all
// requests, and the limit bounds outstanding connections even if upstream hangs.
func (s *Service) runOfficialClaudeCatalog(ctx context.Context) {
	const maxConcurrentRefreshes = 4
	var workers sync.WaitGroup
	defer workers.Wait()
	running := make(map[string]*officialClaudeRefresh)
	finished := make(chan string, maxConcurrentRefreshes)
	waiting := s.dueOfficialClaudeCatalogs(running)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	expiry := time.NewTimer(s.expireClaudeCatalogGrants(ctx))
	defer expiry.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if len(waiting) > 0 && len(running) < maxConcurrentRefreshes {
			job := waiting[0]
			waiting = waiting[1:]
			requestCtx, cancel := context.WithCancel(proxyutil.WithEgress(ctx, job.route))
			job.cancel = cancel
			running[job.auth.ID] = job
			workers.Go(func() {
				defer cancel()
				s.refreshOfficialClaudeCatalog(requestCtx, job.cfg, job.auth)
				select {
				case finished <- job.auth.ID:
				case <-ctx.Done():
				}
			})
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			expiry.Reset(s.expireClaudeCatalogGrants(ctx))
		case <-ticker.C:
			waiting = s.dueOfficialClaudeCatalogs(running)
		case id := <-finished:
			delete(running, id)
		}
	}
}

func (s *Service) dueOfficialClaudeCatalogs(running map[string]*officialClaudeRefresh) []*officialClaudeRefresh {
	cfg := s.modelRegistrationConfig()
	eligible := make(map[string]bool)
	present := make(map[string]claudeCatalogOwner)
	var waiting []*officialClaudeRefresh
	enabled := cfg != nil && cfg.ClaudeCode.OfficialModelDiscovery
	if s.coreManager != nil {
		for _, auth := range s.coreManager.List() {
			owner := officialClaudeOwner(auth)
			present[auth.ID] = owner
			if !enabled || auth.Disabled || auth.Status == coreauth.StatusDisabled || !executor.HasOfficialClaudeCatalog(auth) {
				continue
			}
			route, allowed := officialClaudeCatalogRoute(cfg, owner.account)
			if !allowed {
				log.WithField("auth_index", auth.EnsureIndex()).Debug("skipped Claude catalog refresh without an unambiguous pool route")
				continue
			}
			eligible[auth.ID] = true
			if previous := running[auth.ID]; previous != nil {
				if previous.cfg != cfg || officialClaudeOwner(previous.auth) != owner || previous.auth.CredentialVersion != auth.CredentialVersion {
					previous.cancel()
				}
				continue
			}
			waiting = append(waiting, &officialClaudeRefresh{cfg: cfg, auth: auth, route: route})
		}
	}
	for id, previous := range running {
		if !eligible[id] {
			previous.cancel()
		}
	}
	s.claudeCatalogMu.Lock()
	for id, snapshot := range s.claudeCatalogs {
		if owner, ok := present[id]; !ok || snapshot.owner != owner {
			delete(s.claudeCatalogs, id)
		} else if !enabled {
			// Disabling discovery drops grants and models, but cannot shorten
			// Retry-After for the very same registration.
			if snapshot.backoff.RetryAt.After(time.Now()) || snapshot.fable.Backoff.RetryAt.After(time.Now()) {
				s.claudeCatalogs[id] = claudeCatalogSnapshot{owner: owner, backoff: snapshot.backoff, fable: helps.ClaudeFableAccess{Backoff: snapshot.fable.Backoff}}
			} else {
				delete(s.claudeCatalogs, id)
			}
		}
	}
	s.claudeCatalogMu.Unlock()
	return waiting
}

func (s *Service) currentClaudeCatalogAuth(auth *coreauth.Auth) *coreauth.Auth {
	latest, ok := s.latestAuthForModelRegistration(auth.ID)
	if !ok || latest.Disabled || latest.Status == coreauth.StatusDisabled || !executor.HasOfficialClaudeCatalog(latest) ||
		officialClaudeOwner(latest) != officialClaudeOwner(auth) || latest.CredentialVersion != auth.CredentialVersion ||
		latest.ProxyURL != auth.ProxyURL || !reflect.DeepEqual(latest.Attributes, auth.Attributes) {
		return nil
	}
	return latest
}

func (s *Service) refreshOfficialClaudeCatalog(ctx context.Context, cfg *config.Config, auth *coreauth.Auth) {
	if cfg != s.modelRegistrationConfig() || s.currentClaudeCatalogAuth(auth) == nil || ctx.Err() != nil {
		return
	}
	owner := officialClaudeOwner(auth)
	s.claudeCatalogMu.RLock()
	snapshot := s.claudeCatalogs[auth.ID]
	s.claudeCatalogMu.RUnlock()
	if snapshot.owner != owner {
		snapshot = claudeCatalogSnapshot{owner: owner}
	}
	if time.Now().Before(snapshot.backoff.RetryAt) {
		return
	}
	previousAccess := snapshot.fable
	withdraw := func() {
		// A slow alias lookup must not defer a revocation. Only remove models
		// here. Publishing new IDs still requires the complete catalog.
		lost := func(model *ModelInfo) bool {
			return snapshot.fable.LostAccess(previousAccess, model.Name)
		}
		if slices.ContainsFunc(snapshot.models, lost) {
			snapshot.models = slices.DeleteFunc(slices.Clone(snapshot.models), lost)
			if !s.publishClaudeCatalog(ctx, cfg, auth, snapshot) {
				s.retainClaudeCatalogRestrictions(ctx, auth, snapshot)
			}
		}
	}
	models, err := executor.NewClaudeExecutor(cfg).RefreshOfficialModels(ctx, auth, &snapshot.fable, withdraw)
	if limited, ok := err.(*executor.ClaudeCatalogRateLimit); ok {
		snapshot.backoff.Failed(auth.EnsureIndex(), limited.Stage, http.StatusTooManyRequests, limited.RetryAfter)
	} else if err == nil {
		snapshot.backoff.Recovered(auth.EnsureIndex())
		snapshot.models = models
	} else if ctx.Err() == nil {
		log.WithField("auth_index", auth.EnsureIndex()).WithError(err).
			WithField("retained", len(snapshot.models)).Warn("Claude catalog refresh failed")
	}
	// A stale worker can only restrict access or extend a cooldown.
	if !s.publishClaudeCatalog(ctx, cfg, auth, snapshot) && (!previousAccess.Expiry().IsZero() ||
		snapshot.backoff.RetryAt.After(time.Now()) || snapshot.fable.Backoff.RetryAt.After(time.Now())) {
		s.retainClaudeCatalogRestrictions(ctx, auth, snapshot)
	}
}

func (s *Service) publishClaudeCatalog(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, snapshot claudeCatalogSnapshot) bool {
	latest := s.currentClaudeCatalogAuth(auth)
	if latest == nil {
		return false
	}
	s.cfgMu.RLock()
	if s.cfg != cfg || ctx.Err() != nil {
		s.cfgMu.RUnlock()
		return false
	}
	changed := false
	published := s.applyAuthModelRegistration(auth, func() {
		s.claudeCatalogMu.Lock()
		defer s.claudeCatalogMu.Unlock()
		// The expiry timer can change the live snapshot while this job waits.
		current := s.claudeCatalogs[auth.ID]
		snapshot.models = snapshot.unexpiredModels(time.Now())
		changed = (snapshot.models != nil && (current.owner != snapshot.owner || current.models == nil)) || !sameClaudeCatalog(current.models, snapshot.models)
		// Cache updates (especially backoff) survive unchanged catalogs and
		// failures in alias discovery after the permission check.
		if s.claudeCatalogs == nil {
			s.claudeCatalogs = make(map[string]claudeCatalogSnapshot)
		}
		s.claudeCatalogs[auth.ID] = snapshot
	})
	s.cfgMu.RUnlock()
	if changed && s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil) {
		log.WithField("auth_index", auth.EnsureIndex()).Infof("Claude official catalog refreshed: %d supported model IDs", len(snapshot.models))
	}
	return published
}

func (s *Service) retainClaudeCatalogRestrictions(ctx context.Context, auth *coreauth.Auth, pending claudeCatalogSnapshot) {
	id := auth.ID
	latest, ok := s.latestAuthForModelRegistration(id)
	if !ok || officialClaudeOwner(latest) != pending.owner {
		return
	}
	changed := false
	s.applyAuthModelRegistration(latest, func() {
		s.claudeCatalogMu.Lock()
		defer s.claudeCatalogMu.Unlock()
		current := s.claudeCatalogs[id]
		if current.owner != pending.owner {
			current = claudeCatalogSnapshot{owner: pending.owner}
		}
		if latest.CredentialVersion == auth.CredentialVersion && !current.fable.Expiry().IsZero() {
			before := current.fable
			current.fable.RestrictTo(pending.fable)
			models := slices.DeleteFunc(slices.Clone(current.models), func(model *ModelInfo) bool {
				return current.fable.LostAccess(before, model.Name)
			})
			changed = len(models) != len(current.models)
			current.models = models
		}
		if pending.fable.Backoff.RetryAt.After(current.fable.Backoff.RetryAt) {
			current.fable.Backoff = pending.fable.Backoff
		}
		if pending.backoff.RetryAt.After(current.backoff.RetryAt) {
			current.backoff = pending.backoff
		}
		if s.claudeCatalogs == nil {
			s.claudeCatalogs = make(map[string]claudeCatalogSnapshot)
		}
		s.claudeCatalogs[id] = current
	})
	if changed && !latest.Disabled && latest.Status != coreauth.StatusDisabled {
		// The worker may already be canceled. Update local registration only
		// after releasing the manager and catalog locks.
		s.refreshModelRegistrationForAuthWithContext(context.WithoutCancel(ctx), latest, nil)
	}
}
