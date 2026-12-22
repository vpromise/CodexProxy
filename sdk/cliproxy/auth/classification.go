package auth

import (
	"strings"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/claude"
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
	if a == nil {
		return ""
	}
	if kind := normalizeAuthKind(authAttribute(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if kind := normalizeAuthKind(authMetadataString(a, AttributeAuthKind)); kind != "" {
		return kind
	}
	if authAttribute(a, AttributeAPIKey) != "" {
		return AuthKindAPIKey
	}
	if authHasOAuthMetadata(a) {
		return AuthKindOAuth
	}
	return ""
}

// IsCodexOAuth also recognizes metadata records reloaded without a provider field.
func (a *Auth) IsCodexOAuth() bool {
	if a == nil {
		return false
	}
	provider := strings.TrimSpace(a.Provider)
	if provider == "" {
		provider = authMetadataString(a, "type")
	}
	return strings.EqualFold(provider, "codex") && a.AuthKind() == AuthKindOAuth
}

// AuthSourceKind returns where the Auth entry came from at runtime.
func (a *Auth) AuthSourceKind() string {
	if a == nil {
		return ""
	}
	if strings.EqualFold(authAttribute(a, AttributeRuntimeOnly), "true") {
		return AuthSourceMemory
	}
	if source := normalizeAuthSourceKind(authAttribute(a, AttributeSourceBackend)); source != "" {
		return source
	}
	source := authAttribute(a, AttributeSource)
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
	if authAttribute(a, AttributePath) != "" {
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

func authHasOAuthMetadata(auth *Auth) bool {
	if auth == nil || len(auth.Metadata) == 0 {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token", "email", "token_type", "expires_at", "expired"} {
		if authMetadataString(auth, key) != "" {
			return true
		}
	}
	if token, ok := auth.Metadata["token"].(map[string]any); ok && len(token) > 0 {
		return true
	}
	return false
}

func authAttribute(auth *Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func authMetadataString(auth *Auth, key string) string {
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
	if a == nil {
		return ""
	}
	raw, _ := file[AttributeAuthKind].(string)
	if strings.TrimSpace(raw) != "" && authMetadataString(a, AttributeAuthKind) == "" {
		if a.Metadata == nil {
			a.Metadata = make(map[string]any)
		}
		a.Metadata[AttributeAuthKind] = raw
	}
	kind := authAttribute(a, AttributeAuthKind)
	if kind == "" {
		kind = authMetadataString(a, AttributeAuthKind)
	}
	if normalized := normalizeAuthKind(kind); normalized != "" {
		kind = normalized
	}
	if kind == "" && authAttribute(a, AttributeAPIKey) != "" {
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
	if a == nil || a.AuthSourceKind() == AuthSourceConfig {
		return false
	}
	file := a.AuthSourceKind() == AuthSourceFile || authAttribute(a, AttributeSourceBackend) == AuthSourceFile ||
		authAttribute(a, AttributePath) != "" || strings.TrimSpace(a.FileName) != ""
	return file && a.AuthKind() == AuthKindAPIKey
}

// StaticAPIKey reads an explicit file key without copying secrets into
// runtime attributes or treating an undeclared metadata field as a key.
func (a *Auth) StaticAPIKey() string {
	if key := authAttribute(a, AttributeAPIKey); key != "" {
		return key
	}
	if a == nil {
		return ""
	}
	// Claude preparation can update shared metadata during request setup.
	// Only explicit kinds need a lookup here, never inferred OAuth state.
	kind := normalizeAuthKind(authAttribute(a, AttributeAuthKind))
	if kind == "" {
		kind = normalizeAuthKind(claudeauth.ReadMetadataString(&a.Metadata, AttributeAuthKind))
	}
	if kind == AuthKindAPIKey {
		return strings.TrimSpace(claudeauth.ReadMetadataString(&a.Metadata, AttributeAPIKey))
	}
	return ""
}

// RedactFileKey removes credential values echoed in display fields. Callers
// retain the original fields for file operations and credential selection.
func (a *Auth) RedactFileKey(value string) string {
	if value == "" || !a.IsFileAPIKey() {
		return value
	}
	for _, key := range []string{AttributeAPIKey, "access_token", "refresh_token", "id_token", "token"} {
		for _, secret := range []string{authAttribute(a, key), authMetadataString(a, key)} {
			if secret != "" {
				value = strings.ReplaceAll(value, secret, "[REDACTED]")
			}
		}
	}
	return value
}
