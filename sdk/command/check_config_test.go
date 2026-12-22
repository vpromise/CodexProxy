package command

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestConfigPreflightReadOnly(t *testing.T) {
	for _, tt := range []struct {
		yaml  string
		valid bool
	}{
		{"port: 8901\nrouting: {strategy: wrr}\nremote-management: {secret-key: never-print}\n", true},
		{"port: 70000", false}, {"routing: {strategy: never-print}", false}, {"tls: {enable: true}", false}, {"port: never-print", false}, {"", false}, {"routing: {session-affinity-ttl: -1s}", false},
	} {
		root := t.TempDir()
		path := filepath.Join(root, "config.yaml")
		if err := os.WriteFile(path, []byte(tt.yaml), 0600); err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		args := []string{"--config=" + path, "--check-config"}
		code := runConfigCheck(args, "", &b)
		var report configCheckReport
		if !wantsConfigCheck(args) || json.Unmarshal(b.Bytes(), &report) != nil || report.Valid != tt.valid || (code == 0) != tt.valid || bytes.Contains(b.Bytes(), []byte("never-print")) {
			t.Fatalf("status=%d report=%s", code, b.String())
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != tt.yaml {
			t.Fatal("preflight modified config")
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
			t.Fatal("preflight created files")
		}
	}
}
