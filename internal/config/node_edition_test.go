package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStandaloneRejectsEnabledNodeOnLoadAndReload(t *testing.T) {
	for _, tc := range []struct {
		input    string
		rejected bool
	}{
		{"console-node: {enabled: true}", true}, {"console-node: {enabled: false}", false}, {"port: 1234", false},
	} {
		data := []byte(tc.input)
		p := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		_, loadErr := LoadConfig(p)
		_, parseErr := ParseConfigBytes(data)
		for _, err := range []error{loadErr, parseErr} {
			if (err != nil) != tc.rejected || err != nil && !strings.Contains(err.Error(), "managed node executable") {
				t.Fatalf("%q: unexpected error %v", tc.input, err)
			}
		}
	}
}
