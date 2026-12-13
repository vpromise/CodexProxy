package helps

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	log "github.com/sirupsen/logrus"
)

func TestClaudeCatalogBackoffLogFields(t *testing.T) {
	var buf bytes.Buffer
	logger := log.StandardLogger()
	out, formatter, level := logger.Out, logger.Formatter, logger.GetLevel()
	t.Cleanup(func() {
		logger.SetOutput(out)
		logger.SetFormatter(formatter)
		logger.SetLevel(level)
	})
	logger.SetOutput(&buf)
	logger.SetFormatter(&logging.LogFormatter{})
	logger.SetLevel(log.InfoLevel)
	var b ClaudeCatalogBackoff
	b.Failed("fixture", "usage", http.StatusTooManyRequests, 10*time.Minute)
	for _, want := range []string{`catalog_stage="usage"`, "catalog_status=429", "catalog_failures=1", "catalog_retry_at=" + b.RetryAt.UTC().Format(time.RFC3339)} {
		if !bytes.Contains(buf.Bytes(), []byte(want)) {
			t.Errorf("missing %q in %s", want, buf.String())
		}
	}
	buf.Reset()
	b.Failed("fixture", "usage", http.StatusTooManyRequests, 10*time.Minute)
	if buf.Len() != 0 {
		t.Fatalf("duplicate warning: %s", buf.String())
	}
	b.Recovered("fixture")
	if !bytes.Contains(buf.Bytes(), []byte(`catalog_stage="usage"`)) || !bytes.Contains(buf.Bytes(), []byte("catalog_failures=2")) || bytes.Contains(buf.Bytes(), []byte("catalog_retry_at=")) {
		t.Errorf("unexpected recovery log: %s", buf.String())
	}
}

const (
	fableTestID  = "claude-fable-5-2"
	fableTestPro = `{"organization":{"organization_type":"claude_pro"}}`
	fableTestMax = `{"organization":{"organization_type":"claude_max"}}`
	fableTestYes = `{"extra_usage":{"is_enabled":true,"credits_can_pay":"yes"}}`
	fableTestNo  = `{"extra_usage":{"is_enabled":false,"credits_can_pay":"no"}}`
)

type fableProbe struct {
	profile, usage             string
	profiles, usages           int
	profileStatus, usageStatus int
	retryAfter                 time.Duration
}

func (p *fableProbe) fetch(path string, dst any) (int, time.Duration, error) {
	var status int
	var body string
	switch path {
	case "/api/oauth/profile":
		p.profiles++
		body, status = p.profile, p.profileStatus
	case "/api/oauth/usage":
		p.usages++
		body, status = p.usage, p.usageStatus
	default:
		panic(path)
	}
	if status != 0 {
		return status, p.retryAfter, errors.New("test failure")
	}
	return http.StatusOK, 0, json.Unmarshal([]byte(body), dst)
}

func (p *fableProbe) lookup(t *testing.T) func() bool {
	var access ClaudeFableAccess
	return func() bool {
		return access.Resolve(t.Context(), "fixture", []string{fableTestID}, p.fetch)[fableTestID]
	}
}

func TestClaudeFableAccessBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fableProbe{profile: fableTestPro, usage: fableTestYes, usageStatus: 429}
		resolve := p.lookup(t)
		for i, mins := range []int{5, 10, 20, 40, 60, 60} {
			if resolve() || p.usages != i+1 {
				t.Fatalf("attempt %d: unexpected grant or usage count %d", i, p.usages)
			}
			time.Sleep(time.Duration(mins)*time.Minute - time.Second)
			if resolve() || p.usages != i+1 {
				t.Fatalf("retried before %d minutes", mins)
			}
			time.Sleep(time.Second)
		}
		p.usageStatus = 0
		if !resolve() || p.profiles != 1 || p.usages != 7 {
			t.Fatal("failed to recover without reloading the profile")
		}
		time.Sleep(30 * time.Minute)
		p.usageStatus = 503
		if !resolve() || p.usages != 8 {
			t.Fatal("transient failure removed a verified model")
		}
		time.Sleep(5 * time.Minute)
		p.usage = fableTestNo
		p.usageStatus = 0
		if resolve() || p.usages != 9 {
			t.Fatal("successful lookup did not reset backoff or revoke access")
		}
	})
}

func TestClaudeFableAccessTransientFailureIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var a ClaudeFableAccess
		p := fableProbe{profile: fableTestPro, usage: fableTestYes}
		ids := []string{fableTestID}
		resolve := func() map[string]bool { return a.Resolve(t.Context(), "fixture", ids, p.fetch) }
		if !resolve()[fableTestID] {
			t.Fatal("missing initial grant")
		}
		time.Sleep(30 * time.Minute)
		ids = append(ids, "claude-fable-new")
		p.usageStatus, p.retryAfter = 429, 2*time.Hour
		if got := resolve(); !got[fableTestID] || got[ids[1]] {
			t.Fatalf("grace period changed previous grant: %v", got)
		}
		time.Sleep(30 * time.Minute)
		if len(resolve()) != 0 || p.usages != 2 {
			t.Fatal("server delay must not extend the previous grant")
		}
		time.Sleep(90*time.Minute - time.Second)
		if len(resolve()) != 0 || p.usages != 2 {
			t.Fatal("long Retry-After was truncated")
		}
		time.Sleep(time.Second)
		p.usageStatus = 0
		if !resolve()[ids[1]] || p.usages != 3 {
			t.Fatal("verification did not resume on schedule")
		}
	})
}

func TestClaudeFableAccessProfileAndDenialTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fableProbe{profile: fableTestPro, usage: fableTestNo}
		resolve := p.lookup(t)
		for range 360 {
			if resolve() {
				t.Fatal("unexpected access")
			}
			time.Sleep(time.Minute)
		}
		if p.profiles != 1 || p.usages != 1 {
			t.Fatalf("denied plan made %d profile and %d usage calls", p.profiles, p.usages)
		}
		p.profile = fableTestMax
		for range 360 {
			if !resolve() {
				t.Fatal("missing included plan access")
			}
			time.Sleep(time.Minute)
		}
		if p.profiles != 2 || p.usages != 1 {
			t.Fatalf("included plan totals: %d profile and %d usage calls", p.profiles, p.usages)
		}
		p.profile, p.usageStatus = fableTestPro, 429
		if resolve() {
			t.Fatal("changed plan inherited old grant while usage unavailable")
		}
	})
}

func TestClaudeFableAccessInvalidAndRejectedResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fableProbe{profile: fableTestPro, usage: fableTestYes, profileStatus: 429}
		resolve := p.lookup(t)
		if resolve() || resolve() || p.profiles != 1 || p.usages != 0 {
			t.Fatal("unverified profile granted access or ignored cooldown")
		}
		time.Sleep(5 * time.Minute)
		p.profileStatus = 0
		if !resolve() {
			t.Fatal("did not recover after profile failure")
		}
		time.Sleep(30 * time.Minute)
		p.usage = "{}"
		if !resolve() {
			t.Fatal("incomplete response was treated as a denial")
		}
		time.Sleep(5 * time.Minute)
		p.usageStatus = http.StatusForbidden
		if resolve() {
			t.Fatal("forbidden usage kept stale access")
		}
	})
}

func TestClaudeFableAccessIndependentExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := fableProbe{profile: fableTestPro, usage: fableTestYes}
		resolve := p.lookup(t)
		if !resolve() {
			t.Fatal("missing initial grant")
		}
		time.Sleep(30 * time.Minute)
		p.usage = fableTestNo
		if resolve() {
			t.Fatal("revoked grant survived")
		}
		time.Sleep(330 * time.Minute)
		if resolve() || p.profiles != 2 || p.usages != 2 {
			t.Fatal("refreshing the same profile shortened the denial cache")
		}
		time.Sleep(30 * time.Minute)
		p.usage = `{"extra_usage":{"is_enabled":true}}`
		if resolve() || p.usages != 3 {
			t.Fatal("incomplete payment information granted access")
		}
		time.Sleep(5 * time.Minute)
		p.usage = fableTestYes
		if !resolve() || p.usages != 4 {
			t.Fatal("incomplete payment information was cached as a confirmed denial")
		}
	})
}

func TestClaudeFableAccessReevaluatesCatalogWithCachedGrant(t *testing.T) {
	for _, tc := range []struct {
		name, profile, usage string
		wantUsages           int
	}{
		{"included", fableTestMax, "", 0},
		{"credits", fableTestPro, fableTestYes, 1},
		{"scoped", fableTestPro, `{"extra_usage":{"is_enabled":false},"limits":[{"kind":"weekly_scoped","scope":{"model":{"id":"claude-fable-5-2"}}}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a ClaudeFableAccess
			p := fableProbe{profile: tc.profile, usage: tc.usage}
			ids := []string{"claude-fable-5-1"}
			initial := a.Resolve(t.Context(), "fixture", ids, p.fetch)
			ids = append(ids, fableTestID)
			got := a.Resolve(t.Context(), "fixture", ids, p.fetch)
			if !got[fableTestID] || (tc.name == "scoped" && got[ids[0]]) || initial[fableTestID] || p.profiles != 1 || p.usages != tc.wantUsages {
				t.Fatalf("initial=%v after catalog change=%v profiles=%d usages=%d", initial, got, p.profiles, p.usages)
			}
		})
	}
}
