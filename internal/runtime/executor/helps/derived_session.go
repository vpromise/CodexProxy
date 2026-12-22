package helps

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
)

// DerivedSessionID returns the first context-derived session identity in metadata order.
func DerivedSessionID(metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if derivedID := cliproxysession.DerivedID(metadata); derivedID != "" {
			return derivedID
		}
	}
	return ""
}

// DerivedSessionUUID maps a derived session identity to a provider-scoped stable UUID.
func DerivedSessionUUID(provider string, metadataSets ...map[string]any) string {
	return stableProviderSessionUUID(provider, "derived-session", DerivedSessionID(metadataSets...))
}

// ProviderSessionUUID prefers a long-lived execution session and falls back to the derived identity.
func ProviderSessionUUID(provider string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if executionID := metadataString(metadata, cliproxyexecutor.ExecutionSessionMetadataKey); executionID != "" {
			return stableProviderSessionUUID(provider, "execution-session", executionID)
		}
	}
	return DerivedSessionUUID(provider, metadataSets...)
}

func stableProviderSessionUUID(provider string, kind string, identityValue string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	identityValue = strings.TrimSpace(identityValue)
	if provider == "" || identityValue == "" {
		return ""
	}
	identity := strings.Join([]string{"cli-proxy-api", provider, kind, identityValue}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
}

func metadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}

// CodexHeaderSessionUUID separates caller-owned sessions from routing and execution IDs.
func CodexHeaderSessionUUID(ctx context.Context, metadata map[string]any, headers http.Header) string {
	for _, name := range []string{"X-Session-Id", "Session-Id", "Session_id", "X-Session-Affinity"} {
		for key, values := range headers {
			if !strings.EqualFold(key, name) {
				continue
			}
			for _, raw := range values {
				id := cliproxysession.NormalizeExplicitID(raw)
				if id == "" {
					continue
				}
				caller := metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
				if caller == "" {
					caller = cliproxysession.CallerScope(APIKeyFromContext(ctx))
				}
				kind := "header:"
				if name == "X-Session-Affinity" {
					kind = "affinity:"
				}
				return stableProviderSessionUUID("codex", "header-session", caller+"\x00"+kind+id)
			}
		}
	}
	return ""
}
