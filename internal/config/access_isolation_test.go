package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreservePoolAccountIDsRequiresUniqueRecord(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, scenario := range []string{"same-key", "new-duplicate", "old-duplicates", "changed-key", "explicit-id"} {
			t.Run(provider+"/"+scenario, func(t *testing.T) {
				previous := &Config{}
				next := &Config{}
				old := []CodexKey{{APIKey: "synthetic-key", PoolAccountID: "record-one"}}
				incoming := []CodexKey{{APIKey: "synthetic-key", Prefix: "edited"}}
				want := ""
				switch scenario {
				case "same-key":
					want = "record-one"
				case "new-duplicate":
					incoming = append(incoming, CodexKey{APIKey: "synthetic-key", Prefix: "new"})
				case "old-duplicates":
					old = append(old, CodexKey{APIKey: "synthetic-key", PoolAccountID: "record-two"})
				case "changed-key":
					incoming[0].APIKey = "synthetic-replacement"
				case "explicit-id":
					incoming[0].PoolAccountID, want = "explicit-record", "explicit-record"
				}
				if provider == "codex" {
					previous.CodexKey, next.CodexKey = old, incoming
				} else {
					for _, entry := range old {
						previous.ClaudeKey = append(previous.ClaudeKey, ClaudeKey{APIKey: entry.APIKey, PoolAccountID: entry.PoolAccountID})
					}
					for _, entry := range incoming {
						next.ClaudeKey = append(next.ClaudeKey, ClaudeKey{APIKey: entry.APIKey, PoolAccountID: entry.PoolAccountID})
					}
				}
				next.PreservePoolAccountIDs(previous)
				if provider == "codex" {
					for _, entry := range next.CodexKey {
						if entry.PoolAccountID != want {
							t.Fatalf("pool ID = %q, want %q", entry.PoolAccountID, want)
						}
					}
				} else {
					for _, entry := range next.ClaudeKey {
						if entry.PoolAccountID != want {
							t.Fatalf("pool ID = %q, want %q", entry.PoolAccountID, want)
						}
					}
				}
			})
		}
	}
}

func TestClaudePoolNativeBodyConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`access-isolation:
  enabled: true
  pools:
    - id: one
      name: One
      provider: claude
      preserve-native-body: true
    - id: two
      name: Two
      provider: claude
      caller-managed-cache: true
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	pools := cfg.AccessIsolation.Pools
	if len(pools) != 2 || !pools[0].PreserveNativeBody || pools[1].PreserveNativeBody ||
		pools[0].CallerManagedCache || !pools[1].CallerManagedCache || cfg.ClaudeCode.NativeAPICompatibility {
		t.Fatal("pool option was lost or broadened")
	}
	pools[0].Provider = "codex"
	if cfg.ValidateAccessIsolation() == nil {
		t.Fatal("accepted a Claude-only option on a Codex pool")
	}
}
