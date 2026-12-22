package helps

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaudeFirstPartyRequestClass(t *testing.T) {
	const key = "X-Claude-1P-Request-Class"
	for _, tc := range []struct {
		version, path string
		native        bool
		want          string
	}{
		{"321", "messages", true, ""}, {"344", "messages", false, ""}, {"345", "messages", false, "main"}, {"351", "messages", true, "native"}, {"351", "messages", false, "main"}, {"351", "messages/count_tokens", true, ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/"+tc.path, nil)
		req.Header.Set("User-Agent", "claude-cli/2.1."+tc.version+" (external, cli)")
		in := http.Header{}
		in.Set(key, "native")
		ApplyClaudeCodeRequestMetadata(req, []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello"}]}`), in, tc.native, nil)
		if got := req.Header.Get(key); got != tc.want {
			t.Errorf("%+v got %q", tc, got)
		}
	}
}
