package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// EnrollmentRecord is the on-disk self-service invitation format.
type EnrollmentRecord = selfServiceRecord

func (r *selfServiceRecord) DisplayStatus() string { return r.invitationStatus() }

// AccountRuntime snapshots the configuration and auth manager under the same lock.
func (h *Handler) AccountRuntime() (*config.Config, *coreauth.Manager) {
	runtime := h.snapshotAuthFileRuntime()
	return runtime.cfg, runtime.manager
}

func ResolveAccountDirectory(path string) (string, error) {
	dir, err := util.ResolveAuthDir(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

// EnrollmentStore points to the same record directory and shares the writer lock with local management.
type EnrollmentStore struct{ dir string }

func OpenEnrollmentStore(authDir string) EnrollmentStore {
	return EnrollmentStore{dir: authDir + ".self-service-oauth"}
}
func (s EnrollmentStore) Read(id string) (*EnrollmentRecord, error) {
	selfServiceMu.Lock()
	defer selfServiceMu.Unlock()
	return selfServiceRead(s.dir, id)
}
func (s EnrollmentStore) List() ([]*EnrollmentRecord, error) {
	selfServiceMu.Lock()
	defer selfServiceMu.Unlock()
	return selfServiceList(s.dir)
}
func (s EnrollmentStore) DeleteInvitation(c *gin.Context, owns func(*EnrollmentRecord) bool) {
	deleteSelfServiceInvitation(c, s.dir, owns)
}

// DeleteTerminalEnrollment keeps the standalone delete API unchanged. The managed
// node must independently confirm that an accepted account has actually gone.
func (s EnrollmentStore) DeleteTerminalEnrollment(c *gin.Context, owns, removed func(*EnrollmentRecord) bool) {
	deleteEnrollmentIf(c, s.dir, owns, func(r *EnrollmentRecord) bool {
		if r.Console == nil || owns == nil || len(r.Credentials) != 0 {
			return false
		}
		switch r.DisplayStatus() {
		case "revoked", "expired", "failed", "rejected":
			return r.FileName == ""
		case "accepted":
			return removed != nil && removed(r)
		}
		return false
	})
}

// Invite checks capacity and uniqueness and returns the one-time bearer only after a successful write.
func (s EnrollmentStore) Invite(row *EnrollmentRecord) (string, error) {
	selfServiceMu.Lock()
	defer selfServiceMu.Unlock()
	if row == nil || !selfServiceID(row.ID) {
		return "", errors.New("invalid record identity")
	}
	rows, err := selfServiceList(s.dir)
	if err != nil {
		return "", err
	}
	if len(rows) >= selfServiceRecordLimit {
		return "", errors.New("intake full")
	}
	if _, err = selfServiceRead(s.dir, row.ID); !os.IsNotExist(err) {
		return "", errors.New("intake exists")
	}
	secret, err := selfServiceRandom(32)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(secret))
	row.TokenHash = hex.EncodeToString(hash[:])
	if err = selfServiceWrite(s.dir, row); err != nil {
		return "", err
	}
	return row.ID + "." + secret, nil
}

// UpdatePendingEnrollment serializes renewal with approval, revocation and account changes.
// A failed callback leaves the pending record available for reconciliation.
func (h *Handler) UpdatePendingEnrollment(s EnrollmentStore, id string, update func(*EnrollmentRecord) error) error {
	selfServiceMu.Lock()
	defer selfServiceMu.Unlock()
	h.authStatusMu.Lock()
	defer h.authStatusMu.Unlock()
	row, err := selfServiceRead(s.dir, id)
	if err != nil || row.Status != "pending" {
		return errors.New("renewal changed")
	}
	if _, err = h.selfServiceRecordConfig(row); err != nil {
		return err
	}
	if err = update(row); err != nil {
		return err
	}
	return selfServiceWrite(s.dir, row)
}

// PatchAccount persists a checked credential mutation and notifies the running service.
func (h *Handler) PatchAccount(ctx context.Context, a *coreauth.Auth, update func(*coreauth.Auth) error) error {
	runtime := h.snapshotAuthFileRuntime()
	if a == nil || runtime.manager == nil {
		return errors.New("auth manager unavailable")
	}
	updated, err := runtime.manager.PatchAuth(ctx, a.ID, a.RegistrationEpoch, func(latest *coreauth.Auth) error {
		if latest.Generation != a.Generation || latest.CredentialVersion != a.CredentialVersion {
			return errors.New("account changed")
		}
		return update(latest)
	})
	if err != nil {
		return err
	}
	if updated == nil {
		return errors.New("account changed")
	}
	if runtime.postPersistHook != nil {
		return runtime.postPersistHook(ctx, updated)
	}
	return nil
}

// SetAccountDisabledIf keeps the caller's revision check and the persisted change under the status lock.
func (h *Handler) SetAccountDisabledIf(ctx context.Context, disabled bool, check func() (*coreauth.Auth, error)) error {
	h.authStatusMu.Lock()
	defer h.authStatusMu.Unlock()
	a, err := check()
	if err != nil {
		return err
	}
	return h.PatchAccount(ctx, a, func(latest *coreauth.Auth) error { applyAuthDisabledState(latest, disabled); return nil })
}

func (h *Handler) AccountPolicy(a *coreauth.Auth) (identity string, cfg *config.Config, revision string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if a != nil {
		identity = h.persistedPoolIdentity(a)
	}
	revision, _ = h.accessRevision()
	return identity, h.cfg.CloneForRuntime(), revision
}

func (h *Handler) AssignDisabledAccount(ctx context.Context, a *coreauth.Auth, poolID, provider, route string) error {
	h.authStatusMu.Lock()
	defer h.authStatusMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if a == nil || h.authManager == nil {
		return errors.New("account changed")
	}
	current, ok := h.authManager.GetByID(a.ID)
	if !ok || !current.Disabled || current.Provider != provider || current.ProxyURL != route || current.RegistrationEpoch != a.RegistrationEpoch || current.Generation != a.Generation || current.CredentialVersion != a.CredentialVersion {
		return errors.New("account changed")
	}
	identity := h.persistedPoolIdentity(current)
	if identity == "" {
		return errors.New("identity not ready")
	}
	// Re-read and validate the latest policy under the management save lock.
	next, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		return err
	}
	found := false
	for i := range next.AccessIsolation.Pools {
		p := &next.AccessIsolation.Pools[i]
		if p.ID != poolID {
			continue
		}
		if p.Provider != provider {
			return errors.New("pool changed")
		}
		if p.Egress != nil && p.Egress.Mode == "direct-ip" && route != "direct-ip://"+p.Egress.SourceIP {
			return errors.New("pool exit changed")
		}
		found = true
		exists := false
		for _, id := range p.Accounts {
			exists = exists || id == identity
		}
		if !exists {
			p.Accounts = append(p.Accounts, identity)
		}
	}
	if !found || !next.AccessIsolation.Enabled {
		return errors.New("pool removed")
	}
	if err = h.validatePoolAccounts(next); err != nil {
		return err
	}
	if err = config.SaveConfigPreserveComments(h.configFilePath, next); err != nil {
		return err
	}
	h.cfg = next
	snapshot := h.reloadSnapshotConfigLocked()
	h.reloadConfigAfterManagementSaveAsync(ctx, snapshot)
	return nil
}

// ErrPoolKeyRemoved indicates that a previously issued key was removed.
var ErrPoolKeyRemoved = errors.New("key removed or changed")

// IssuePoolKey recovers an existing scoped key or creates one at the expected policy revision.
func (h *Handler) IssuePoolKey(ctx context.Context, poolID, name, prefix, note, expected string, create bool) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	next, err := config.LoadConfig(h.configFilePath)
	if err != nil {
		return "", err
	}
	if !next.AccessIsolation.Enabled || next.Home.Enabled {
		return "", errors.New("isolation required")
	}
	found := false
	for _, pool := range next.AccessIsolation.Pools {
		if pool.ID == poolID {
			found = true
		}
	}
	if !found {
		return "", errors.New("pool unavailable")
	}
	for _, binding := range next.AccessIsolation.Keys {
		if binding.Name == name {
			present := false
			for _, key := range next.APIKeys {
				present = present || key == binding.Key
			}
			if binding.Pool != poolID || !present {
				return "", errors.New("key changed")
			}
			return binding.Key, nil
		}
	}
	// An old completed receipt must never recreate an administrator-deleted key.
	if !create {
		return "", ErrPoolKeyRemoved
	}
	revision, err := h.accessRevision()
	if err != nil || expected == "" || revision != expected {
		return "", errors.New("policy changed")
	}
	secret, err := selfServiceRandom(32)
	if err != nil {
		return "", err
	}
	key := prefix + secret
	next.APIKeys = append(next.APIKeys, key)
	next.AccessIsolation.Keys = append(next.AccessIsolation.Keys, config.ClientKeyBinding{Key: key, Name: name, Pool: poolID, Note: note})
	if err = next.ValidateAccessIsolation(); err == nil {
		err = config.SaveConfigPreserveComments(h.configFilePath, next)
	}
	if err != nil {
		return "", err
	}
	h.cfg = next
	h.reloadConfigAfterManagementSaveAsync(ctx, h.reloadSnapshotConfigLocked())
	return key, nil
}
