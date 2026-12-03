package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// ConsoleBinding travels with a credential, never in public model or intake responses.
type ConsoleBinding struct {
	NodeID         string `json:"node_id"`
	InstanceID     string `json:"instance_id"`
	ProfileID      string `json:"profile_id"`
	ProfileVersion string `json:"profile_version"`
	ProxyURL       string `json:"proxy_url"`
}

func ConsoleCredentialBinding(a *Auth) (*ConsoleBinding, error) {
	if a == nil || a.Metadata == nil {
		return nil, nil
	}
	value, exists := a.Metadata["console_binding"]
	if !exists {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("invalid console binding")
	}
	var b ConsoleBinding
	if json.Unmarshal(raw, &b) != nil || b.NodeID == "" || b.InstanceID == "" || b.ProfileID == "" || b.ProfileVersion == "" || b.ProxyURL == "" {
		return nil, fmt.Errorf("invalid console binding")
	}
	return &b, nil
}

// CredentialOwnerPolicy validates the immutable binding against the running owner's configuration.
type CredentialOwnerPolicy func(context.Context, *config.Config, *Auth, *ConsoleBinding) bool

var ownerPolicy atomic.Pointer[CredentialOwnerPolicy]

// RegisterCredentialOwnerPolicy is called once by the distribution entry point before startup.
func RegisterCredentialOwnerPolicy(policy CredentialOwnerPolicy) {
	if policy == nil || !ownerPolicy.CompareAndSwap(nil, &policy) {
		panic("credential owner policy must be registered once before startup")
	}
	config.EnableManagedNodes()
}

// ValidateConsoleCredential rejects stale owners and routes before any upstream call.
func ValidateConsoleCredential(ctx context.Context, cfg *config.Config, a *Auth) error {
	b, err := ConsoleCredentialBinding(a)
	if err != nil {
		return consoleBindingError()
	}
	if b == nil {
		return nil
	}
	policy := ownerPolicy.Load()
	if policy == nil || !(*policy)(ctx, cfg, a, b) {
		return consoleBindingError()
	}
	return nil
}

func consoleBindingError() error {
	return NewRequestScopedError("console_route_unavailable: Managed account owner or egress changed; administrator reconciliation required", 503)
}
