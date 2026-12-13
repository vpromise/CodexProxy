package helps

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	claudeProfileTTL = 6 * time.Hour
	fableGrantTTL    = 30 * time.Minute
	fableDeniedTTL   = 6 * time.Hour
	fableGrace       = 30 * time.Minute
)

type claudePlan struct {
	Type string `json:"organization_type"`
	Seat string `json:"seat_tier"`
}

// ClaudeFableAccess belongs to one registration's catalog. Refresh a local
// copy and publish it only if the registration still matches. Maps are immutable.
type ClaudeFableAccess struct {
	plan         claudePlan
	profileUntil time.Time
	grant        fableGrant
	allowed      map[string]bool
	validUntil   time.Time
	Backoff      ClaudeCatalogBackoff
}

// ClaudeCatalogBackoff is scoped to one registration and one kind of lookup.
type ClaudeCatalogBackoff struct {
	RetryAt    time.Time
	failures   int
	lastStage  string
	lastStatus int
}

type claudeCatalogFetch func(path string, dst any) (int, time.Duration, error)

// Resolve returns only verified IDs. An unavailable check may briefly retain
// previously verified IDs, but can never make a new model available.
func (a *ClaudeFableAccess) Resolve(ctx context.Context, index string, ids []string, fetch claudeCatalogFetch) map[string]bool {
	now := time.Now()
	if now.Before(a.Backoff.RetryAt) {
		return a.previous(now)
	}
	if !now.Before(a.profileUntil) {
		var profile struct {
			Organization claudePlan `json:"organization"`
		}
		status, wait, err := fetch("/api/oauth/profile", &profile)
		// A canceled worker must still convey a rate limit or revocation.
		if ctx.Err() != nil && err != nil && !claudeCatalogRestriction(status) {
			return nil
		}
		if err != nil || profile.Organization.Type == "" {
			return a.failed(index, "profile", status, wait)
		}
		if a.plan != profile.Organization {
			a.allowed = nil
			a.validUntil = time.Time{}
		}
		a.plan = profile.Organization
		a.profileUntil = time.Now().Add(claudeProfileTTL)
	}
	if time.Now().Before(a.validUntil) {
		a.Backoff.Recovered(index)
		return a.match(ids)
	}

	grant := fableGrant{family: a.plan.includesFable()}
	if !grant.family && a.plan.Type != "claude_free" {
		if ctx.Err() != nil {
			return nil
		}
		var usage claudeFableUsage
		status, wait, err := fetch("/api/oauth/usage", &usage)
		if ctx.Err() != nil && err != nil && !claudeCatalogRestriction(status) {
			return nil
		}
		var known bool
		if err == nil {
			grant, known = usage.grant(ids)
		}
		if !known {
			return a.failed(index, "usage", status, wait)
		}
	}
	a.Backoff.Recovered(index)
	a.grant = grant
	a.validUntil = time.Now().Add(fableGrantTTL)
	if !grant.family && len(grant.scoped) == 0 {
		a.validUntil = time.Now().Add(fableDeniedTTL)
	} else if a.validUntil.After(a.profileUntil) {
		a.validUntil = a.profileUntil
	}
	return a.match(ids)
}

func claudeCatalogRestriction(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusUnauthorized || status == http.StatusForbidden
}

// RestrictTo applies only withdrawals from a superseded worker. Neither a
// newly granted ID nor an extended lifetime may cross a configuration change.
func (a *ClaudeFableAccess) RestrictTo(pending ClaudeFableAccess) {
	if len(a.allowed) == 0 {
		return
	}
	allowed := pending.previous(time.Now())
	kept := make(map[string]bool)
	for id := range a.allowed {
		if allowed[id] {
			kept[id] = true
		}
	}
	if len(kept) == len(a.allowed) {
		return
	}
	if len(kept) == 0 {
		*a = ClaudeFableAccess{Backoff: a.Backoff}
		// A verified denial is safe to cache. A failed lookup or a grant
		// for a different set of models cannot provide a negative TTL.
		if !pending.grant.family && len(pending.grant.scoped) == 0 && pending.validUntil.After(time.Now()) {
			a.plan, a.profileUntil, a.validUntil = pending.plan, pending.profileUntil, pending.validUntil
		}
		return
	}
	a.allowed = kept
	a.grant = fableGrant{scoped: kept}
}

func (p claudePlan) includesFable() bool {
	return p.Type == "claude_max" || p.Type == "claude_ultra" ||
		((p.Type == "claude_team" || p.Type == "claude_enterprise") && p.Seat == "premium")
}

// Cache the entitlement independently of which models happened to be listed.
// Only a fresh entitlement can authorize a newly advertised model.
type fableGrant struct {
	family bool
	scoped map[string]bool
}

func (a *ClaudeFableAccess) match(ids []string) map[string]bool {
	allowed := make(map[string]bool)
	for _, id := range ids {
		if a.grant.family || a.grant.scoped[id] {
			allowed[id] = true
		}
	}
	a.allowed = allowed
	return allowed
}

func (b *ClaudeCatalogBackoff) Recovered(index string) {
	if b.failures == 0 {
		return
	}
	log.WithFields(log.Fields{"auth_index": index, "catalog_stage": b.lastStage, "catalog_failures": b.failures}).
		Info("Claude catalog lookup recovered")
	*b = ClaudeCatalogBackoff{}
}

func (a *ClaudeFableAccess) previous(now time.Time) map[string]bool {
	if now.Before(a.Expiry()) {
		return a.allowed
	}
	return nil
}

// Expiry is the latest time at which an unavailable lookup may keep a grant.
func (a *ClaudeFableAccess) Expiry() time.Time {
	if len(a.allowed) == 0 {
		return time.Time{}
	}
	return a.validUntil.Add(fableGrace)
}

// LostAccess also covers aliases, whose canonical ID is the model name.
// A later catalog failure must not preserve an expired or revoked grant.
func (a *ClaudeFableAccess) LostAccess(previous ClaudeFableAccess, canonical string) bool {
	return previous.allowed[canonical] && !a.previous(time.Now())[canonical]
}

func (a *ClaudeFableAccess) failed(index, stage string, status int, retryAfter time.Duration) map[string]bool {
	now := time.Now()
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		a.allowed = nil
		a.validUntil = time.Time{}
		a.profileUntil = time.Time{}
	}
	a.Backoff.Failed(index, stage, status, retryAfter)
	return a.previous(now)
}

func (b *ClaudeCatalogBackoff) Failed(index, stage string, status int, retryAfter time.Duration) {
	now := time.Now()
	// Honor longer server delays, including HTTP dates. A missing or zero
	// Retry-After must not restart a lookup on every catalog tick.
	delay := min(5*time.Minute<<min(b.failures, 4), time.Hour)
	b.RetryAt = now.Add(max(delay, retryAfter))
	b.failures++
	if b.failures == 1 || stage != b.lastStage || status != b.lastStatus {
		log.WithFields(log.Fields{
			"auth_index": index, "catalog_stage": stage, "catalog_status": status, "catalog_failures": b.failures,
			"catalog_retry_at": b.RetryAt.UTC().Format(time.RFC3339),
		}).Warn("Claude catalog lookup unavailable")
	}
	b.lastStage, b.lastStatus = stage, status
}

type claudeFableUsage struct {
	Limits []struct {
		Kind  string `json:"kind"`
		Scope struct {
			Model struct {
				ID   string `json:"id"`
				Name string `json:"display_name"`
			} `json:"model"`
		} `json:"scope"`
	} `json:"limits"`
	Extra struct {
		Enabled *bool  `json:"is_enabled"`
		CanPay  string `json:"credits_can_pay"`
	} `json:"extra_usage"`
}

// A scoped allowance is sufficient by itself. Without one, incomplete
// payment information is neither a verified denial nor a new grant.
func (usage *claudeFableUsage) grant(ids []string) (fableGrant, bool) {
	extra := usage.Extra
	if extra.Enabled != nil && *extra.Enabled && extra.CanPay == "yes" {
		return fableGrant{family: true}, true
	}
	var grant fableGrant
	for _, limit := range usage.Limits {
		if limit.Kind != "weekly_scoped" {
			continue
		}
		model := limit.Scope.Model
		if model.ID == "fable" || (model.ID == "" && strings.EqualFold(model.Name, "Fable")) {
			return fableGrant{family: true}, true
		}
		if strings.HasPrefix(model.ID, "claude-fable-") || slices.Contains(ids, model.ID) {
			if grant.scoped == nil {
				grant.scoped = make(map[string]bool)
			}
			grant.scoped[model.ID] = true
		}
	}
	denied := extra.CanPay == "no" || (extra.Enabled != nil && !*extra.Enabled)
	return grant, denied || len(grant.scoped) > 0
}
