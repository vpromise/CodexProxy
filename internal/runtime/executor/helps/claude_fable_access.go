package helps

import (
	"context"
	"net/http"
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
	allowed      map[string]bool
	validUntil   time.Time
	retryAt      time.Time
	failures     int
	lastStage    string
	lastStatus   int
}

type claudeCatalogFetch func(path string, dst any) (int, time.Duration, error)

// Resolve returns only verified IDs. An unavailable check may briefly retain
// previously verified IDs, but can never make a new model available.
func (a *ClaudeFableAccess) Resolve(ctx context.Context, index string, ids []string, fetch claudeCatalogFetch) map[string]bool {
	now := time.Now()
	if now.Before(a.retryAt) {
		return a.previous(now)
	}
	if !now.Before(a.profileUntil) {
		var profile struct {
			Organization claudePlan `json:"organization"`
		}
		status, wait, err := fetch("/api/oauth/profile", &profile)
		if ctx.Err() != nil {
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
		a.recovered(index)
		return a.allowed
	}

	var usage claudeFableUsage
	included := a.plan.Type == "claude_max" || a.plan.Type == "claude_ultra" ||
		((a.plan.Type == "claude_team" || a.plan.Type == "claude_enterprise") && a.plan.Seat == "premium")
	checkUsage := !included && a.plan.Type != "claude_free"
	if checkUsage {
		status, wait, err := fetch("/api/oauth/usage", &usage)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return a.failed(index, "usage", status, wait)
		}
	}
	allowed := make(map[string]bool)
	for _, id := range ids {
		if included || usage.allows(id) {
			allowed[id] = true
		}
	}
	ttl := fableGrantTTL
	if len(allowed) == 0 {
		// A scoped allowance is sufficient by itself. Without one, missing
		// payment information is not a verified denial or a grant.
		if checkUsage && usage.Extra.CanPay != "no" && (usage.Extra.Enabled == nil || *usage.Extra.Enabled) {
			return a.failed(index, "usage", http.StatusOK, 0)
		}
		ttl = fableDeniedTTL
	}
	a.recovered(index)
	a.allowed = allowed
	a.validUntil = time.Now().Add(ttl)
	if len(allowed) > 0 && a.validUntil.After(a.profileUntil) {
		a.validUntil = a.profileUntil
	}
	return allowed
}

func (a *ClaudeFableAccess) recovered(index string) {
	if a.failures == 0 {
		return
	}
	log.WithFields(log.Fields{"auth_index": index, "stage": a.lastStage, "failures": a.failures}).
		Info("Claude Fable access check recovered")
	a.retryAt, a.failures, a.lastStage, a.lastStatus = time.Time{}, 0, "", 0
}

func (a *ClaudeFableAccess) previous(now time.Time) map[string]bool {
	if now.Before(a.validUntil.Add(fableGrace)) {
		return a.allowed
	}
	return nil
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
	// Honor longer server delays, including HTTP dates. A missing or zero
	// Retry-After must not restart a lookup on every catalog tick.
	delay := min(5*time.Minute<<min(a.failures, 4), time.Hour)
	a.retryAt = now.Add(max(delay, retryAfter))
	a.failures++
	if a.failures == 1 || stage != a.lastStage || status != a.lastStatus {
		log.WithFields(log.Fields{
			"auth_index": index, "stage": stage, "status": status, "failures": a.failures,
			"retry_at": a.retryAt.UTC().Format(time.RFC3339),
		}).Warn("Claude Fable access check unavailable")
	}
	a.lastStage, a.lastStatus = stage, status
	return a.previous(now)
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

func (usage *claudeFableUsage) allows(id string) bool {
	if usage.Extra.Enabled != nil && *usage.Extra.Enabled && usage.Extra.CanPay == "yes" {
		return true
	}
	// A spent weekly quota still represents a supported model.
	for _, limit := range usage.Limits {
		if limit.Kind != "weekly_scoped" {
			continue
		}
		model := limit.Scope.Model
		if model.ID == id || model.ID == "fable" || (model.ID == "" && strings.EqualFold(model.Name, "Fable")) {
			return true
		}
	}
	return false
}
