package auth

import (
	"context"
	"net/http"
	"testing"
	"time"
)

type cooldownRestoreStore struct {
	recordingCooldownStateStore
	onLoad func()
}

func (s *cooldownRestoreStore) Load(ctx context.Context) ([]CooldownStateRecord, error) {
	records, err := s.recordingCooldownStateStore.Load(ctx)
	if s.onLoad != nil {
		s.onLoad()
	}
	return records, err
}

func TestRestoreAccountUnauthorizedCooldownBindsCredential(t *testing.T) {
	ctx := context.Background()
	credential := func(token string) *Auth {
		return &Auth{ID: "claude", Provider: "claude", Metadata: map[string]any{"access_token": token}}
	}
	now := time.Now()
	old := credential("old")
	applyAuthFailureState(old, &Error{HTTPStatus: http.StatusUnauthorized}, nil, now, false)
	record, ok := authCooldownStateRecord(old, now)
	if !ok {
		t.Fatal("account 401 was not recorded")
	}

	for _, tc := range []struct {
		name             string
		token            string
		replacements     []string
		wantUnauthorized bool
		legacy           bool
		quota            bool
		disabled         bool
	}{
		{name: "same credential after restart", token: "old", wantUnauthorized: true},
		{name: "different credential after restart", token: "new"},
		{name: "replacement during load", token: "old", replacements: []string{"new"}},
		{name: "edit and revert during load", token: "old", replacements: []string{"new", "old"}},
		{name: "legacy record without ownership", token: "old", legacy: true},
		{name: "legacy record retains quota", token: "old", legacy: true, quota: true},
		{name: "replaced credential retains quota", token: "new", quota: true},
		{name: "manual disable", token: "old", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			incoming := credential(tc.token)
			incoming.Disabled = tc.disabled
			if _, err := manager.Register(ctx, incoming); err != nil {
				t.Fatal(err)
			}
			fixture := record
			if tc.legacy {
				fixture = CooldownStateRecord{
					Provider: record.Provider, AuthID: record.AuthID, NextRetryAfter: record.NextRetryAfter,
					Reason: record.Reason, LastError: record.LastError, UpdatedAt: record.UpdatedAt,
				}
			}
			quotaDeadline := now.Add(10 * time.Minute)
			if tc.quota {
				fixture.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: quotaDeadline}
				fixture.NonUnauthorizedRetryAfter = quotaDeadline
			}
			store := &cooldownRestoreStore{recordingCooldownStateStore: recordingCooldownStateStore{load: []CooldownStateRecord{fixture}}}
			store.onLoad = func() {
				for _, token := range tc.replacements {
					if _, err := manager.Update(ctx, credential(token)); err != nil {
						t.Fatal(err)
					}
				}
			}
			manager.SetCooldownStateStore(store)
			if err := manager.RestoreCooldownStates(ctx); err != nil {
				t.Fatal(err)
			}
			got, _ := manager.GetByID(old.ID)
			if unauthorized := isUnauthorizedState(got.LastError, got.StatusMessage); unauthorized != tc.wantUnauthorized {
				t.Fatalf("restored 401 = %v, want %v", unauthorized, tc.wantUnauthorized)
			}
			if got.Unavailable != (tc.wantUnauthorized || tc.quota) || got.Quota.Exceeded != tc.quota || got.Disabled != tc.disabled {
				t.Fatalf("unexpected restored flags: unavailable=%t quota=%t disabled=%t", got.Unavailable, got.Quota.Exceeded, got.Disabled)
			}
			if tc.quota && (!got.NextRetryAfter.Equal(quotaDeadline) || !got.Quota.NextRecoverAt.Equal(quotaDeadline)) {
				t.Fatalf("quota deadline = %v, retry at %v, want %v", got.Quota.NextRecoverAt, got.NextRetryAfter, quotaDeadline)
			}
			if tc.wantUnauthorized && !got.accountUnauthorizedDeadline(now).Equal(record.NextRetryAfter) {
				t.Fatal("restored lock was not recognized as an account failure")
			}
		})
	}
}
