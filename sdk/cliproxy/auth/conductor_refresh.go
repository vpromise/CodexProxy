package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	log "github.com/sirupsen/logrus"
)

type claudeOAuthRefreshState uint8

const (
	claudeRefreshSignInRequired claudeOAuthRefreshState = iota + 1
	claudeRefreshAccessRejected
)

// RequiresSignIn reports a confirmed terminal Claude OAuth refresh failure for
// this credential. A still-valid access token can continue to serve requests.
func (a *Auth) RequiresSignIn() bool {
	return a != nil && a.claudeRefreshState != 0
}

// SignInBlocksDispatch reports whether the credential needs sign-in and has
// exhausted its remaining access token.
func (a *Auth) SignInBlocksDispatch(now time.Time) bool {
	return a.RequiresSignIn() &&
		(a.claudeRefreshState == claudeRefreshAccessRejected || !a.HasValidAccessToken(now))
}

func retainClaudeRefreshState(previous, next *Auth, credentialsChanged bool) {
	if previous.RequiresSignIn() && !credentialsChanged && next.AuthKind() == AuthKindOAuth {
		next.claudeRefreshState = previous.claudeRefreshState
	} else {
		next.claudeRefreshState = 0
	}
}

// RefreshEvaluator allows runtime state to override refresh decisions.
type RefreshEvaluator interface {
	ShouldRefresh(now time.Time, auth *Auth) bool
}

const (
	refreshCheckInterval  = 5 * time.Second
	refreshMaxConcurrency = 16
	refreshPendingBackoff = time.Minute
	refreshFailureBackoff = 5 * time.Minute
	// refreshIneffectiveBackoff throttles refresh attempts when an executor returns
	// success but the auth still evaluates as needing refresh (e.g. token expiry
	// wasn't updated). Without this guard, the auto-refresh loop can tight-loop and
	// burn CPU at idle.
	refreshIneffectiveBackoff = 30 * time.Second
	quotaBackoffBase          = time.Second
	quotaBackoffMax           = 30 * time.Minute
	minQuotaCooldownFloor     = 10 * time.Second
	transientErrorCooldown    = time.Minute
)

// StartAutoRefresh launches a background loop that evaluates auth freshness
// every few seconds and triggers refresh operations when required.
// Only one loop is kept alive; starting a new one cancels the previous run.
func (m *Manager) StartAutoRefresh(parent context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = refreshCheckInterval
	}

	m.mu.Lock()
	cancelPrev := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancelPrev != nil {
		cancelPrev()
	}

	ctx, cancelCtx := context.WithCancel(parent)
	workers := refreshMaxConcurrency
	if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil && cfg.AuthAutoRefreshWorkers > 0 {
		workers = cfg.AuthAutoRefreshWorkers
	}
	loop := newAuthAutoRefreshLoop(m, interval, workers)

	m.mu.Lock()
	m.refreshCancel = cancelCtx
	m.refreshLoop = loop
	m.mu.Unlock()

	loop.rebuild(time.Now())
	go loop.run(ctx)
	go m.runLocalCodexRefreshSaves(ctx)
}

// StopAutoRefresh cancels the background refresh loop, if running.
// It also stops the selector if it implements StoppableSelector.
func (m *Manager) StopAutoRefresh() {
	m.mu.Lock()
	cancel := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Stop selector if it implements StoppableSelector (e.g., SessionAffinitySelector)
	if stoppable, ok := m.selector.(StoppableSelector); ok {
		stoppable.Stop()
	}
}

func (m *Manager) queueRefreshReschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.queueReschedule(authID)
}

func (m *Manager) queueRefreshUnschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.remove(authID)
}

func (m *Manager) shouldRefresh(a *Auth, now time.Time) bool {
	if a == nil || a.Disabled || a.Status == StatusDisabled || a.AuthKind() == AuthKindAPIKey {
		return false
	}
	if a.RequiresSignIn() || hasUnauthorizedAuthFailure(a) || m.claudeRefreshUnavailable(a) {
		return false
	}
	if !a.NextRefreshAfter.IsZero() && now.Before(a.NextRefreshAfter) {
		return false
	}
	if evaluator, ok := a.Runtime.(RefreshEvaluator); ok && evaluator != nil {
		return evaluator.ShouldRefresh(now, a)
	}

	next, ok := nextRefreshCheckAt(now, a, refreshCheckInterval)
	return ok && !next.After(now)
}

func (m *Manager) claudeRefreshUnavailable(a *Auth) bool {
	if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "claude") || m.HomeEnabled() {
		return false
	}
	if evaluator, ok := a.Runtime.(RefreshEvaluator); ok && evaluator != nil {
		return false
	}
	return !authHasRefreshCredential(a)
}

// When a refresh leaves the new token inside its lead window, try again
// halfway to expiry. Do not postpone a short-lived token beyond expiry.
func expiryRefreshDue(last, expiry time.Time, lead time.Duration) time.Time {
	due := expiry.Add(-lead)
	if lead <= 0 || last.IsZero() || !expiry.After(last) || due.After(last) {
		return due
	}
	remaining := expiry.Sub(last)
	step := remaining / 2
	minStep := refreshIneffectiveBackoff
	if lead < minStep {
		minStep = lead
	}
	if step < minStep {
		step = minStep
	}
	if step > remaining {
		step = remaining
	}
	return last.Add(step)
}

// An identical exchange result can be a capped token. Schedule from
// this attempt without recording a fictitious successful token replacement.
func ineffectiveRefreshDue(base, updated *Auth, now time.Time) time.Time {
	fallback := now.Add(refreshIneffectiveBackoff)
	if !codexAccessNotReplaced(base, updated) || authAccessToken(updated) == "" {
		return fallback
	}
	if _, custom := updated.Runtime.(RefreshEvaluator); custom {
		return fallback
	}
	expiry, ok := updated.ExpirationTime()
	if !ok || !expiry.After(now) {
		return fallback
	}
	lead := authPreferredInterval(updated)
	if lead <= 0 {
		configured := ProviderRefreshLead("codex", updated.Runtime)
		if configured == nil {
			return fallback
		}
		lead = *configured
	}
	if expiry.Sub(now) > lead {
		return fallback
	}
	return expiryRefreshDue(now, expiry, lead)
}

func authPreferredInterval(a *Auth) time.Duration {
	if a == nil {
		return 0
	}
	if d := durationFromMetadata(a.Metadata, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	if d := durationFromAttributes(a.Attributes, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	return 0
}

func durationFromMetadata(meta map[string]any, keys ...string) time.Duration {
	if len(meta) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if dur := parseDurationValue(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func durationFromAttributes(attrs map[string]string, keys ...string) time.Duration {
	if len(attrs) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := attrs[key]; ok {
			if dur := parseDurationString(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func parseDurationValue(val any) time.Duration {
	switch v := val.(type) {
	case time.Duration:
		if v <= 0 {
			return 0
		}
		return v
	case int:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int32:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint32:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint64:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case float32:
		if v <= 0 {
			return 0
		}
		return time.Duration(float64(v) * float64(time.Second))
	case float64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v * float64(time.Second))
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i <= 0 {
				return 0
			}
			return time.Duration(i) * time.Second
		}
		if f, err := v.Float64(); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	case string:
		return parseDurationString(v)
	}
	return 0
}

func parseDurationString(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if dur, err := time.ParseDuration(s); err == nil && dur > 0 {
		return dur
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return 0
}

var lastRefreshKeys = [...]string{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"}

// LastRefreshTimestampFromMetadata reads the first valid refresh timestamp,
// preserving alias precedence and accepting seconds, milliseconds and RFC3339.
func LastRefreshTimestampFromMetadata(meta map[string]any) (time.Time, bool) {
	for _, key := range lastRefreshKeys {
		if ts, ok := parseRefreshTimestamp(meta[key]); ok {
			return ts, true
		}
	}
	return time.Time{}, false
}

func parseRefreshTimestamp(raw any) (time.Time, bool) {
	switch v := raw.(type) {
	case int:
		raw = int64(v)
	case time.Time:
		if !v.IsZero() && v.UTC().Year() >= 1 && v.UTC().Year() <= 9999 {
			return v.UTC(), true
		}
		return time.Time{}, false
	}
	if ts, ok := parseTimeValue(raw); ok && !ts.IsZero() && ts.UTC().Year() >= 1 && ts.UTC().Year() <= 9999 {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func authLastRefreshTimestamp(a *Auth) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if ts, ok := LastRefreshTimestampFromMetadata(a.Metadata); ok {
		return ts, true
	}
	for _, key := range lastRefreshKeys {
		if ts, ok := parseRefreshTimestamp(a.Attributes[key]); ok {
			return ts, true
		}
	}
	return time.Time{}, false
}

func (m *Manager) markRefreshPending(id string, now time.Time) bool {
	m.mu.RLock()
	a := m.auths[id]
	if a == nil {
		m.mu.RUnlock()
		return false
	}
	job := &refreshJob{id: id, epoch: a.RegistrationEpoch, version: a.CredentialVersion, availability: a.availabilityEpoch}
	m.mu.RUnlock()
	return m.reserveRefreshJob(job, now)
}

func (m *Manager) reserveRefreshJob(job *refreshJob, now time.Time) bool {
	id := job.id
	m.mu.Lock()
	auth, ok := m.auths[id]
	if !ok || !job.matches(auth) || auth.Disabled || auth.Status == StatusDisabled || auth.RequiresSignIn() || auth.AuthKind() == AuthKindAPIKey || m.claudeRefreshUnavailable(auth) {
		m.mu.Unlock()
		return false
	}
	if !auth.NextRefreshAfter.IsZero() && now.Before(auth.NextRefreshAfter) {
		m.mu.Unlock()
		return false
	}
	job.until = now.Add(refreshPendingBackoff)
	auth.NextRefreshAfter = job.until
	auth.pendingRefresh = job
	auth.Generation++
	auth.UpdatedAt = now
	m.auths[id] = auth
	m.mu.Unlock()

	m.queueRefreshReschedule(id)
	return true
}

type authRefreshLock struct {
	mu sync.Mutex
}

func authAccessToken(auth *Auth) string {
	if token := authMetadataString(auth, "access_token"); token != "" {
		return token
	}
	return authMetadataString(auth, "accessToken")
}

func authHasRefreshCredential(auth *Auth) bool {
	if authMetadataString(auth, "refresh_token") != "" {
		return true
	}
	return authMetadataString(auth, "refreshToken") != ""
}

// tryRefreshExecutionAuthAfterUnauthorized refreshes OAuth credentials once for
// either a local auth or an ephemeral Home dispatch auth.
func (m *Manager) tryRefreshExecutionAuthAfterUnauthorized(ctx context.Context, executor ProviderExecutor, auth *Auth, execErr error, alreadyTried bool, homeDispatch bool) (*Auth, bool, error) {
	if !homeDispatch {
		refreshed, ok := m.tryRefreshAfterUnauthorized(ctx, auth, execErr, alreadyTried)
		return refreshed, ok, nil
	}
	if m == nil || executor == nil || auth == nil || alreadyTried || execErr == nil {
		return auth, false, nil
	}
	if !isUnauthorizedError(execErr) || auth.AuthKind() != AuthKindOAuth {
		return auth, false, nil
	}

	log.Debugf("unauthorized Home response for %s (%s), refreshing credentials before redispatch", auth.Provider, auth.ID)
	target := auth.Clone()
	updated, errRefresh := executor.Refresh(ctx, target)
	if errRefresh != nil {
		log.Debugf("Home credential refresh before redispatch failed for %s (%s)", auth.Provider, auth.ID)
		return auth, false, errRefresh
	}
	if updated == nil {
		updated = target
	}
	if updated.ID == "" {
		updated.ID = auth.ID
	}
	if updated.Index == "" {
		updated.Index = auth.Index
	}
	if updated.Provider == "" {
		updated.Provider = auth.Provider
	}
	if updated.Runtime == nil {
		updated.Runtime = auth.Runtime
	}
	preserveHomeRoutingAttributes(updated, auth)
	prepared, errPrepare := m.prepareHomeAuthSnapshot(ctx, executor, updated)
	if errPrepare != nil {
		return auth, false, errPrepare
	}
	preserveHomeRoutingAttributes(prepared, auth)
	return prepared, true, nil
}

// RefreshHomeSelectionAfterUnauthorized refreshes the credential snapshot that
// received a 401, or reuses a newer token already installed on the selection.
func (m *Manager) RefreshHomeSelectionAfterUnauthorized(ctx context.Context, selection *HomeDispatchSelection, failedAuth *Auth) (*Auth, bool, error) {
	if m == nil || selection == nil {
		return nil, false, nil
	}
	current := selection.CloneAuth()
	if current.AuthKind() == AuthKindAPIKey || failedAuth.AuthKind() == AuthKindAPIKey {
		return current, false, nil
	}
	if failedAuth == nil {
		failedAuth = current
	}
	if current != nil && failedAuth != nil && current.ID == failedAuth.ID {
		currentToken := authAccessToken(current)
		failedToken := authAccessToken(failedAuth)
		if currentToken != "" && failedToken != "" && currentToken != failedToken {
			prepared, errPrepare := m.prepareHomeAuthSnapshot(ctx, selection.Executor, current)
			if errPrepare != nil {
				return current, false, errPrepare
			}
			preserveHomeRoutingAttributes(prepared, current)
			m.replaceHomeSelectionAuth(selection, prepared)
			return selection.CloneAuth(), true, nil
		}
	}
	refreshed, okRefresh, errRefresh := m.tryRefreshExecutionAuthAfterUnauthorized(ctx, selection.Executor, failedAuth, &Error{HTTPStatus: http.StatusUnauthorized, Message: "upstream unauthorized"}, false, true)
	if errRefresh != nil || !okRefresh {
		return current, false, errRefresh
	}
	m.replaceHomeSelectionAuth(selection, refreshed)
	updated := selection.CloneAuth()
	if updated == nil {
		return nil, false, &Error{Code: "auth_not_found", Message: "refreshed Home auth is unavailable", HTTPStatus: http.StatusServiceUnavailable}
	}
	return updated, true, nil
}

// tryRefreshAfterUnauthorized refreshes local OAuth credentials once after a
// 401 so the current auth can be retried before fallback/suspend.
func (m *Manager) tryRefreshAfterUnauthorized(ctx context.Context, auth *Auth, execErr error, alreadyTried bool) (*Auth, bool) {
	if m == nil || auth == nil || alreadyTried || execErr == nil {
		return auth, false
	}
	// Request-scoped failures describe this request, not stale credentials.
	// Refreshing would turn a direct error response into an implicit retry.
	if isRequestScopedError(execErr) {
		return auth, false
	}
	if !isUnauthorizedError(execErr) || auth.AuthKind() == AuthKindAPIKey || !authHasRefreshCredential(auth) {
		return auth, false
	}
	log.Debugf("unauthorized response for %s (%s), refreshing credentials before fallback", auth.Provider, auth.ID)
	refreshed, errRefresh := m.refreshAuthForRequest(ctx, auth.ID, authAccessToken(auth), auth.RegistrationEpoch)
	if errRefresh != nil || refreshed == nil || refreshed.Disabled || refreshed.Status == StatusDisabled || refreshed.AuthKind() == AuthKindAPIKey {
		log.Debugf("credential refresh before fallback failed for %s (%s): %v", auth.Provider, auth.ID, errRefresh)
		return auth, false
	}
	if codexAccessNotReplaced(auth, refreshed) {
		return auth, false
	}
	return refreshed, true
}

// Renewing a grant alone does not make a rejected access token usable again.
func codexAccessNotReplaced(base, updated *Auth) bool {
	if !base.IsCodexOAuth() {
		return false
	}
	token := authAccessToken(updated)
	return token == "" || token == authAccessToken(base)
}

func (m *Manager) refreshAuth(ctx context.Context, id string) {
	_, _ = m.refreshAuthForRequest(ctx, id, "")
}

// refreshAuthForRequest performs a synchronous credential refresh for the given auth.
// failedAccessToken lets concurrent callers reuse a refresh that already replaced the
// access token that produced the unauthorized response.
func (m *Manager) refreshAuthForRequest(ctx context.Context, id, failedAccessToken string, expectedEpoch ...uint64) (*Auth, error) {
	return m.refreshWithJob(ctx, id, failedAccessToken, nil, expectedEpoch...)
}

func (m *Manager) refreshWithJob(ctx context.Context, id, failedAccessToken string, job *refreshJob, expectedEpoch ...uint64) (*Auth, error) {
	if m == nil {
		return nil, errors.New("auth manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("auth id is empty")
	}

	lockValue, _ := m.refreshLocks.LoadOrStore(id, &authRefreshLock{})
	lock, _ := lockValue.(*authRefreshLock)
	if lock == nil {
		lock = &authRefreshLock{}
		m.refreshLocks.Store(id, lock)
	}
	lock.mu.Lock()
	defer lock.mu.Unlock()

	m.mu.RLock()
	auth := m.auths[id]
	var exec ProviderExecutor
	if auth != nil {
		// Use the same effective provider key as request execution so OpenAI-compat
		// auths registered under namespaced keys still resolve for refresh.
		exec = m.executors[executorKeyFromAuth(auth)]
		auth = auth.Clone()
	}
	m.mu.RUnlock()
	if auth == nil || exec == nil || auth.Disabled || auth.Status == StatusDisabled {
		return nil, errors.New("auth or executor not found")
	}

	if len(expectedEpoch) > 0 && expectedEpoch[0] != 0 && auth.RegistrationEpoch != expectedEpoch[0] {
		return nil, errors.New("credential registration changed before refresh")
	}

	if auth.AuthKind() == AuthKindAPIKey {
		return nil, errors.New("API key credentials do not support OAuth refresh")
	}

	// Another request may already have refreshed this credential.
	if failedAccessToken != "" {
		if currentToken := authAccessToken(auth); currentToken != "" && currentToken != failedAccessToken &&
			!auth.SignInBlocksDispatch(time.Now()) {
			return auth.Clone(), nil
		}
	}
	if auth.RequiresSignIn() {
		return nil, &claudeauth.RefreshTokenExpiredError{}
	}

	// Recheck after taking the per-credential lock: a queued token may have
	// been removed since the job was scheduled.
	if m.claudeRefreshUnavailable(auth) {
		return nil, errors.New("claude credential has no refresh token")
	}
	if job != nil {
		// Commit dispatch under the credential lock. Only unstarted jobs
		// release their pending deadline when canceled.
		m.mu.Lock()
		current := m.auths[id]
		if err := ctx.Err(); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		if !job.matches(current) || current.pendingRefresh != job || !current.NextRefreshAfter.Equal(job.until) ||
			!job.matches(auth) || current.Disabled || current.Status == StatusDisabled || current.RequiresSignIn() {
			m.mu.Unlock()
			return nil, errors.New("queued credential refresh superseded")
		}
		current.pendingRefresh = nil
		auth.pendingRefresh = nil
		m.mu.Unlock()
	}
	base := auth.Clone()
	updated, err := exec.Refresh(ctx, base.Clone())
	if err != nil && errors.Is(err, context.Canceled) {
		log.Debugf("refresh canceled for %s, %s", auth.Provider, auth.ID)
		return nil, err
	}
	log.Debugf("refreshed %s, %s, %v", auth.Provider, auth.ID, err)
	now := time.Now()
	if err != nil {
		unauthorized := isUnauthorizedError(err)
		var expiredRefresh *claudeauth.RefreshTokenExpiredError
		requiresSignIn := strings.EqualFold(base.Provider, "claude") && base.AuthKind() == AuthKindOAuth &&
			errors.As(err, &expiredRefresh)
		var snapshot *Auth
		m.mu.Lock()
		if current := m.auths[id]; current != nil {
			if !sameCredentialSnapshot(base, current) || current.Disabled || current.Status == StatusDisabled {
				m.mu.Unlock()
				return nil, err
			}
			current.pendingRefresh = nil
			current.Generation++
			current.UpdatedAt = now
			if requiresSignIn {
				current.claudeRefreshState = claudeRefreshSignInRequired
				current.NextRefreshAfter = time.Time{}
				snapshot = current.Clone()
				m.mu.Unlock()
				m.scheduler.upsertAuth(snapshot)
				m.queueRefreshReschedule(id)
				m.persistClaudeSignIn(ctx, snapshot)
				return nil, err
			}
			preserveAvailability := authAvailabilityChanged(base, current) || authHasActiveCooldown(current, now)
			if !preserveAvailability {
				current.LastError = refreshErrorFromError(err)
			}

			hasValidAccessToken := current.HasValidAccessToken(now)
			if !hasValidAccessToken {
				if !preserveAvailability {
					current.Unavailable = true
					current.Status = StatusError
				}
				if unauthorized {
					current.NextRefreshAfter = time.Time{}
					if !preserveAvailability {
						current.StatusMessage = "unauthorized"
					}
				} else {
					current.NextRefreshAfter = now.Add(refreshFailureBackoff)
					if !preserveAvailability {
						current.StatusMessage = "token expired"
					}
				}
			} else {
				// Access token remains valid. Preserve current in-flight/cooldown status without overwrite.
				nextRetry := now.Add(refreshFailureBackoff)
				if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && nextRetry.After(exp) {
					nextRetry = exp
				}
				current.NextRefreshAfter = nextRetry

				if !current.Unavailable {
					log.WithFields(log.Fields{"provider": current.Provider, "auth_index": current.Index}).Warn("credential refresh failed; retaining unexpired access token")
				}
			}
			m.auths[id] = current
			snapshot = current.Clone()
		}
		m.mu.Unlock()
		if snapshot != nil {
			m.scheduler.upsertAuth(snapshot)
			m.queueRefreshReschedule(id)
		}
		return nil, err
	}
	if updated == nil {
		updated = base.Clone()
	}
	// Preserve runtime created by the executor during Refresh.
	// If executor didn't set one, fall back to the previous runtime.
	if updated.Runtime == nil {
		updated.Runtime = auth.Runtime
	}
	updated.NextRefreshAfter = time.Time{}
	updated.UpdatedAt = now
	if !codexAccessNotReplaced(base, updated) {
		updated.LastRefreshedAt = now
		updated.LastError = nil
		updated.StatusMessage = ""
		updated.Unavailable = false
		if updated.Status == StatusError || updated.Status == "" {
			updated.Status = StatusActive
		}
		_ = clearUnauthorizedModelStates(updated, now)
	} else if CredentialsChanged(base, updated) {
		updated.LastRefreshedAt = now
	}
	if m.shouldRefresh(updated, now) {
		updated.NextRefreshAfter = ineffectiveRefreshDue(base, updated, now)
	}
	saved, errUpdate := m.UpdateRefreshedAuth(ctx, base, updated)
	if errUpdate != nil {
		log.Debugf("persist refreshed auth %s (%s) failed: %v", auth.Provider, auth.ID, errUpdate)
		return nil, errUpdate
	}
	if saved == nil {
		return nil, fmt.Errorf("auth %s not found", id)
	}
	m.publishAuthModelStates(saved)
	return saved.Clone(), nil
}

// authAvailabilityChanged detects concurrent failures even when their messages
// are identical, and also detects explicit clearing of an older state.
func authAvailabilityChanged(base, current *Auth) bool {
	return base != nil && current != nil && (base.availabilityEpoch != current.availabilityEpoch || !reflect.DeepEqual(base.LastError, current.LastError) ||
		base.Status != current.Status || base.StatusMessage != current.StatusMessage ||
		base.Unavailable != current.Unavailable || !base.NextRetryAfter.Equal(current.NextRetryAfter) ||
		!base.NonUnauthorizedRetryAfter.Equal(current.NonUnauthorizedRetryAfter) ||
		!reflect.DeepEqual(base.Quota, current.Quota) || !reflect.DeepEqual(base.ModelStates, current.ModelStates))
}

func authHasActiveCooldown(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if auth.NextRetryAfter.After(now) || auth.Quota.NextRecoverAt.After(now) || (auth.Quota.Exceeded && auth.Quota.NextRecoverAt.IsZero()) {
		return true
	}
	for _, state := range auth.ModelStates {
		if isModelStateActiveCooldown(state, now) {
			return true
		}
	}
	return false
}
