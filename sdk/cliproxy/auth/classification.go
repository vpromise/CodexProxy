package auth

import (
	"strings"

	baseauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth"
)

const (
	AuthKindAPIKey = "apikey"
	AuthKindOAuth  = "oauth"

	AuthSourceConfig      = "config"
	AuthSourceFile        = "file"
	AuthSourceGit         = "git"
	AuthSourceMemory      = "memory"
	AuthSourceObjectStore = "objectstore"
	AuthSourcePostgres    = "postgres"

	AttributeAPIKey           = "api_key"
	AttributeAuthKind         = "auth_kind"
	AttributeCodexAlphaSearch = "codex_alpha_search"
	AttributeConfigIndex      = "config_index"
	AttributePath             = "path"
	AttributeRuntimeOnly      = "runtime_only"
	AttributeSource           = "source"
	AttributeSourceBackend    = "source_backend"
	AttributeWeight           = "weight"
)

// AuthKind returns the credential kind using explicit metadata first and legacy
// field-shape fallbacks second.
func (a *Auth) AuthKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a.authKindLocked()
}

func (a *Auth) authKindLocked() string {
	if a == nil {
		return ""
	}
	if kind := normalizeAuthKind(authAttributeLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if kind := normalizeAuthKind(authMetadataStringLocked(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if authAttributeLocked(a, AttributeAPIKey) != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadataLocked(a) {
		return AuthKindOAuth
	}
	return ""
}

// IsCodexOAuth also recognizes metadata records reloaded without a provider field.
func (a *Auth) IsCodexOAuth() bool {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	if a == nil {
		return false
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" {
		provider = authMetadataStringLocked(a, "type")
	}
	return strings.EqualFold(provider, "codex") && a.authKindLocked() == AuthKindOAuth
}

// AuthSourceKind returns where the Auth entry came from at runtime.
func (a *Auth) AuthSourceKind() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a.authSourceKindLocked()
}

func (a *Auth) authSourceKindLocked() string {
	if a == nil {
		return ""
	}
	if strings.EqualFold(authAttributeLocked(a, AttributeRuntimeOnly), "true") {
		return AuthSourceMemory
	}
	if source := normalizeAuthSourceKind(authAttributeLocked(a, AttributeSourceBackend)); source != "" {
		return source
	}
	source := authAttributeLocked(a, AttributeSource)
	if source != "" {
		sourceLower := strings.ToLower(source)
		if strings.HasPrefix(sourceLower, AuthSourceConfig+":") {
			return AuthSourceConfig
		}
		if normalized := normalizeAuthSourceKind(source); normalized != "" {
			return normalized
		}
		return AuthSourceFile
	}
	if authAttributeLocked(a, AttributePath) != "" {
		return AuthSourceFile
	}
	if strings.TrimSpace(a.FileName) != "" {
		return AuthSourceFile
	}
	return ""
}

func normalizeAuthKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AuthKindAPIKey, "api_key", "api-key":
		return AuthKindAPIKey
	case AuthKindOAuth, "oauth2":
		return AuthKindOAuth
	default:
		return ""
	}
}

func normalizeAuthSourceKind(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case AuthSourceConfig:
		return AuthSourceConfig
	case AuthSourceFile, "filesystem":
		return AuthSourceFile
	case AuthSourceGit:
		return AuthSourceGit
	case AuthSourceMemory, "runtime", "runtime_only":
		return AuthSourceMemory
	case AuthSourceObjectStore, "object-store":
		return AuthSourceObjectStore
	case AuthSourcePostgres, "postgresql", "database", "db":
		return AuthSourcePostgres
	default:
		return ""
	}
}

func authHasOAuthMetadataLocked(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataStringLocked(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	return false
}

func authAttribute(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authAttributeLocked(auth, key)
}

func authAttributeLocked(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataString(auth *Auth, key string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return authMetadataStringLocked(auth, key)
}

func authMetadataStringLocked(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	switch value := auth.Metadata[key].(type) {
	case string:
		return strings.TrimSpace(value)
	default:
		return ""
	}
}

// ApplyFileAuthKind preserves the file declaration for round trips. A plugin's
// explicit attribute takes precedence, including provider-specific kinds.
// An empty result leaves the loader's legacy default in place.
func ApplyFileAuthKind(a *Auth, file map[string]any) string {
	baseauth.MetadataMu.Lock()
	defer baseauth.MetadataMu.Unlock()
	if a == nil {
		return ""
	}
	raw, _ := file[AttributeAuthKind].(string)
	if strings.TrimSpace(raw) != "" && authMetadataStringLocked(a, AttributeAuthKind) == "" {
		if a.Metadata == nil {
			a.Metadata = make(map[string]any)
		}
		a.Metadata[AttributeAuthKind] = raw
	}
	kind := authAttributeLocked(a, AttributeAuthKind)
	if kind == "" {
		kind = authMetadataStringLocked(a, AttributeAuthKind)
	}
	if normalized := normalizeAuthKind(kind); normalized != "" {
		kind = normalized
	}
	if kind == "" && authAttributeLocked(a, AttributeAPIKey) != "" {
		kind = AuthKindAPIKey
	}
	if kind != "" {
		if a.Attributes == nil {
			a.Attributes = make(map[string]string)
		}
		a.Attributes[AttributeAuthKind] = kind
	}
	return kind
}

// IsFileAPIKey reports whether a static key comes from a credential file,
// including a plugin's virtual record backed by a physical file.
func (a *Auth) IsFileAPIKey() bool {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	return a.isFileAPIKeyLocked()
}

func (a *Auth) isFileAPIKeyLocked() bool {
	if a == nil {
		return false
	}
	source := a.authSourceKindLocked()
	if source == AuthSourceConfig {
		return false
	}
	file := source == AuthSourceFile || authAttributeLocked(a, AttributeSourceBackend) == AuthSourceFile ||
		authAttributeLocked(a, AttributePath) != "" || strings.TrimSpace(a.FileName) != ""
	return file && a.authKindLocked() == AuthKindAPIKey
}

// StaticAPIKey reads an explicit file key without copying secrets into
// runtime attributes or treating an undeclared metadata field as a key.
func (a *Auth) StaticAPIKey() string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	if key := authAttributeLocked(a, AttributeAPIKey); key != "" {
		return key
	}
	if a == nil {
		return ""
	}
	// Claude preparation can update shared metadata during request setup.
	// Only explicit kinds need a lookup here, never inferred OAuth state.
	kind := normalizeAuthKind(authAttributeLocked(a, AttributeAuthKind))
	if kind == "" {
		kind = normalizeAuthKind(authMetadataStringLocked(a, AttributeAuthKind))
	}
	if kind == AuthKindAPIKey {
		return authMetadataStringLocked(a, AttributeAPIKey)
	}
	return ""
}

// RedactFileKey removes credential values echoed in display fields. Callers
// retain the original fields for file operations and credential selection.
func (a *Auth) RedactFileKey(value string) string {
	baseauth.MetadataMu.RLock()
	defer baseauth.MetadataMu.RUnlock()
	if value == "" || !a.isFileAPIKeyLocked() {
		return value
	}
	for _, key := range []string{AttributeAPIKey, "access_token", "refresh_token", "id_token", "token"} {
		for _, secret := range []string{authAttributeLocked(a, key), authMetadataStringLocked(a, key)} {
			if secret != "" {
				value = strings.ReplaceAll(value, secret, "[REDACTED]")
			}
		}
	}
	return value
}
