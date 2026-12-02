package auth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/fileperm"
)

// UsesClaudeCredentialFile includes records reloaded from JSON without typed storage.
func (a *Auth) UsesClaudeCredentialFile() bool {
	if a.Storage != nil {
		_, ok := a.Storage.(*claude.ClaudeTokenStorage)
		return ok
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" {
		provider, _ = a.Metadata["type"].(string)
	}
	return a.Metadata != nil && strings.EqualFold(strings.TrimSpace(provider), "claude")
}

// SaveClaudeCredentialFile stages one complete Claude record for the selected
// store. The result reports whether the requested bytes are already installed,
// including when directory sync fails. Remote callers still publish on a retry.
func (a *Auth) SaveClaudeCredentialFile(path string, requireExisting bool) (bool, error) {
	if a.Metadata == nil {
		a.Metadata = make(map[string]any)
	}
	a.Metadata["disabled"] = a.Disabled
	if storage, ok := a.Storage.(*claude.ClaudeTokenStorage); ok {
		storage.SetMetadata(a.Metadata)
		return storage.SaveCredentialFile(path, requireExisting)
	}

	raw, err := json.Marshal(a.Metadata)
	if err != nil {
		return false, fmt.Errorf("encode Claude credential metadata: %w", err)
	}
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if err == nil && bytes.Equal(bytes.TrimSpace(existing), raw) {
		if err = fileperm.RestrictPrivateFile(path); err != nil {
			return false, err
		}
		return true, fileperm.SyncPrivateFileDirectory(path)
	}
	return fileperm.WritePrivateFileAtomic(path, raw, requireExisting)
}
