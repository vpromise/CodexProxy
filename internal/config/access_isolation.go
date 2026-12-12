package config

import (
	"fmt"
	"net/netip"
	"strings"
)

// AccessIsolation binds client keys to explicit, single-provider account pools.
type AccessIsolation struct {
	Enabled bool               `yaml:"enabled" json:"enabled"`
	Pools   []AccountPool      `yaml:"pools" json:"pools"`
	Keys    []ClientKeyBinding `yaml:"keys" json:"keys"`
}

type AccountPool struct {
	ID       string      `yaml:"id" json:"id"`
	Name     string      `yaml:"name" json:"name"`
	Provider string      `yaml:"provider" json:"provider"`
	Accounts []string    `yaml:"accounts" json:"accounts"`
	Egress   *PoolEgress `yaml:"egress,omitempty" json:"egress,omitempty"`

	// PreserveNativeBody keeps native Claude Messages and token counts caller-owned.
	PreserveNativeBody bool `yaml:"preserve-native-body,omitempty" json:"preserve-native-body,omitempty"`

	// CallerManagedCache limits prompt cache writes to caller-selected breakpoints and lifetimes.
	CallerManagedCache bool `yaml:"caller-managed-cache,omitempty" json:"caller-managed-cache,omitempty"`
}

// PoolEgress selects a local IPv4 for direct upstream connections.
// A nil policy inherits the existing credential/global proxy behavior.
type PoolEgress struct {
	Mode     string `yaml:"mode" json:"mode"`
	SourceIP string `yaml:"source-ip,omitempty" json:"source-ip,omitempty"`
}

func (e *PoolEgress) Validate() error {
	if e == nil {
		return nil
	}
	if e.Mode == "inherit" && e.SourceIP == "" {
		return nil
	}
	if e.Mode != "direct-ip" {
		return fmt.Errorf("egress mode must be inherit or direct-ip")
	}
	ip, err := netip.ParseAddr(e.SourceIP)
	if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return fmt.Errorf("direct-ip egress requires a specific IPv4 source address")
	}
	return nil
}

type ClientKeyBinding struct {
	Key  string `yaml:"key" json:"key"`
	Name string `yaml:"name,omitempty" json:"name"`
	Note string `yaml:"note,omitempty" json:"note"`
	Pool string `yaml:"pool,omitempty" json:"pool"`
}

// ValidateAccessIsolation validates policy independently of account availability.
// Missing accounts fail closed at selection time; an outage must not invalidate config.
func (c *Config) ValidateAccessIsolation() error {
	if c.AccessIsolation.Enabled && c.Home.Enabled {
		return fmt.Errorf("access isolation cannot be enabled with Home")
	}
	pools := make(map[string]bool)
	for _, pool := range c.AccessIsolation.Pools {
		if err := pool.Egress.Validate(); err != nil {
			return fmt.Errorf("account pool %q: %w", pool.ID, err)
		}
		if strings.TrimSpace(pool.ID) == "" || strings.TrimSpace(pool.Name) == "" || pools[pool.ID] {
			return fmt.Errorf("account pools require unique IDs and nonempty names")
		}
		if pool.Provider != "codex" && pool.Provider != "claude" {
			return fmt.Errorf("account pool provider must be codex or claude")
		}
		if (pool.PreserveNativeBody || pool.CallerManagedCache) && pool.Provider != "claude" {
			return fmt.Errorf("account pool %q: native body and cache options require the claude provider", pool.ID)
		}
		pools[pool.ID] = true
		members := make(map[string]bool)
		for _, id := range pool.Accounts {
			if !strings.HasPrefix(id, pool.Provider+":") || members[id] {
				return fmt.Errorf("invalid or duplicate account identity in pool %q", pool.ID)
			}
			members[id] = true
		}
	}
	keys := make(map[string]bool)
	for _, key := range c.AccessIsolation.Keys {
		if strings.TrimSpace(key.Key) == "" || keys[key.Key] {
			return fmt.Errorf("client key bindings require unique nonempty keys")
		}
		keys[key.Key] = true
		if key.Pool != "" && !pools[key.Pool] {
			return fmt.Errorf("client key refers to missing account pool %q", key.Pool)
		}
	}
	return nil
}

// PreservePoolAccountIDs keeps record identity through a verified key edit.
// Ambiguous duplicate keys require an explicit existing record identity.
func (c *Config) PreservePoolAccountIDs(previous *Config) bool {
	changed := false
	if previous == nil {
		return false
	}
	codexCounts, claudeCounts := map[string]int{}, map[string]int{}
	for _, entry := range c.CodexKey {
		codexCounts[entry.APIKey]++
	}
	for _, entry := range c.ClaudeKey {
		claudeCounts[entry.APIKey]++
	}
	for i := range c.CodexKey {
		if c.CodexKey[i].PoolAccountID != "" || codexCounts[c.CodexKey[i].APIKey] != 1 {
			continue
		}
		matches, id := 0, ""
		for _, old := range previous.CodexKey {
			if old.APIKey == c.CodexKey[i].APIKey {
				matches++
				id = old.PoolAccountID
			}
		}
		if matches == 1 && id != "" {
			changed = true
			c.CodexKey[i].PoolAccountID = id
		}
	}
	for i := range c.ClaudeKey {
		if c.ClaudeKey[i].PoolAccountID != "" || claudeCounts[c.ClaudeKey[i].APIKey] != 1 {
			continue
		}
		matches, id := 0, ""
		for _, old := range previous.ClaudeKey {
			if old.APIKey == c.ClaudeKey[i].APIKey {
				matches++
				id = old.PoolAccountID
			}
		}
		if matches == 1 && id != "" {
			changed = true
			c.ClaudeKey[i].PoolAccountID = id
		}
	}
	return changed
}
