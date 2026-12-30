package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// poolResetError changes only the terminal response after all dispatch and
// cooldown bookkeeping has completed. Keep the original error in the chain.
type poolResetError struct {
	cause error
	body  string
	delay time.Duration
}

func (e *poolResetError) Error() string                        { return e.body }
func (e *poolResetError) Unwrap() error                        { return e.cause }
func (e *poolResetError) StatusCode() int                      { return http.StatusTooManyRequests }
func (e *poolResetError) RetryAfter() *time.Duration           { d := e.delay; return &d }
func (e *poolResetError) DownstreamRetryAfter() *time.Duration { return e.RetryAfter() }
func (e *poolResetError) Headers() http.Header {
	h := make(http.Header)
	var provider interface{ Headers() http.Header }
	if errors.As(e.cause, &provider) {
		for k, vs := range provider.Headers() {
			h[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
		}
	}
	h.Set("Retry-After", strconv.FormatInt(poolResetSeconds(e.delay), 10))
	return h
}

func poolResetSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64((d-1)/time.Second) + 1
}

func isCodexQuotaEnvelope(root gjson.Result, prefix string) bool {
	for _, name := range []string{"type", "error_type", "code"} {
		value := strings.TrimSpace(root.Get(prefix + name).Str)
		if strings.EqualFold(value, "usage_limit_reached") || (name == "code" && strings.EqualFold(value, "subscription_sharing_usage_limit_exceeded")) {
			return true
		}
	}
	return false
}

// Only native Codex usage-limit errors can describe a pool-wide reset.
// Ordinary throttling, pinned sessions and mixed pools retain their own hints.
func (m *Manager) terminalPoolReset(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, cause error) error {
	if len(providers) != 1 || providers[0] != "codex" || model == "" || m.HomeEnabled() || pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return cause
	}
	if statusCodeFromError(cause) != http.StatusTooManyRequests || isRequestScopedError(cause) || isRequestTerminatedError(cause) || isRequestStopError(cause) {
		return cause
	}
	raw := cause.Error()
	if !gjson.Valid(raw) {
		return cause
	}
	root := gjson.Parse(raw)
	var prefixes []string
	for _, prefix := range []string{"error.", "body.error.", "response.error.", ""} {
		if isCodexQuotaEnvelope(root, prefix) {
			prefixes = append(prefixes, prefix)
		}
	}
	if len(prefixes) == 0 {
		return cause
	}
	now := time.Now()
	delay := m.codexPoolDelay(ctx, model, opts, now)
	if delay <= 0 {
		return cause
	}
	seconds := poolResetSeconds(delay)
	deadline := now.Add(delay)
	unix := deadline.Unix()
	if deadline.Nanosecond() != 0 {
		unix++
	}
	for _, prefix := range prefixes {
		for _, field := range []string{"resets_at", "resets_in_seconds"} {
			key := prefix + field
			if root.Get(key).Type != gjson.Number {
				continue
			}
			value := seconds
			if field == "resets_at" {
				value = unix
			}
			updated, err := sjson.Set(raw, key, value)
			if err != nil {
				return cause
			}
			raw = updated
		}
	}
	// Some Responses envelopes also carry an embedded copy of Retry-After.
	// Keep the existing casing, JSON scalar type and other headers intact.
	for _, path := range []string{"headers", "body.headers", "response.headers", "error.headers", "body.error.headers", "response.error.headers"} {
		headers := root.Get(path)
		if !headers.IsObject() {
			continue
		}
		for name, value := range headers.Map() {
			if !strings.EqualFold(name, "Retry-After") {
				continue
			}
			var replacement any = seconds
			if value.Type == gjson.String {
				replacement = strconv.FormatInt(seconds, 10)
			} else if value.Type != gjson.Number {
				continue
			}
			updated, err := sjson.Set(raw, path+"."+name, replacement)
			if err != nil {
				return cause
			}
			raw = updated
		}
	}
	return &poolResetError{cause: cause, body: raw, delay: delay}
}

func (m *Manager) codexPoolDelay(ctx context.Context, model string, opts cliproxyexecutor.Options, now time.Time) time.Duration {
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	reg := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var candidates []*Auth
	for _, a := range m.auths {
		if a == nil || a.Disabled || a.Status == StatusDisabled || executorKeyFromAuth(a) != "codex" || !eligibility.allows(a) || !m.authSupportsRouteModel(reg, a, model) {
			continue
		}
		candidates = append(candidates, a)
	}
	// A single credential already has an authoritative upstream delay.
	if len(candidates) < 2 {
		return 0
	}
	_, err := m.availableAuthsForRouteModelAcrossPriorities(candidates, "codex", model, now)
	if IsQuotaCooldownError(err) {
		if delay := retryAfterFromError(err); delay != nil {
			return *delay
		}
	}
	return 0
}
