package auth

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestConsoleBindingFailsClosedWithoutChangingLegacy(t *testing.T) {
	b := &ConsoleBinding{NodeID: "one", InstanceID: "generation", ProfileID: "fixed", ProfileVersion: "1", ProxyURL: "direct-ip://127.0.0.1"}
	cfg := &config.Config{ConsoleNode: config.ConsoleNodeConfig{Enabled: true, NodeID: b.NodeID, InstanceID: b.InstanceID, EgressProfiles: []config.ConsoleEgressProfile{{ID: b.ProfileID, Version: b.ProfileVersion, ProxyURL: b.ProxyURL}}}}
	a := &Auth{ProxyURL: b.ProxyURL, Metadata: map[string]any{"console_binding": b}}
	for _, owner := range []any{b, nil, "broken"} {
		a.Metadata["console_binding"] = owner
		if e := ValidateConsoleCredential(context.Background(), cfg, a); e == nil || !isRequestScopedError(e) {
			t.Fatal("managed credential available without an owner policy")
		}
	}
	if e := ValidateConsoleCredential(context.Background(), nil, &Auth{}); e != nil {
		t.Fatal("legacy behavior changed")
	}
}
