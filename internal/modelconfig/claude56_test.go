package modelconfig

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
)

func TestClaude56Capabilities(t *testing.T) {
	for _, id := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		for _, name := range []string{id, "anthropic/" + id + "(high)"} {
			info := ResolveModelInfo(name, "claude", nil)
			if info.ID != name || info.ContextLength != 1000000 || info.MaxCompletionTokens != 128000 || info.Thinking == nil || info.Thinking.ZeroAllowed || len(info.Thinking.Levels) != 5 || !thinking.ClaudeModelChecksThinkingPrefix(info) {
				t.Fatalf("incomplete model %s", name)
			}
			for _, body := range []string{`{"thinking":{"type":"disabled"}}`, `{"thinking":{"type":"between_tools"}}`, `{"thinking":{"type":"enabled","budget_tokens":1024}}`, `{"tool_choice":{"type":"any"}}`} {
				if thinking.ValidateNativeClaudeModelRequest([]byte(body), info, thinking.ClaudeNativeRequestOptions{}) == nil {
					t.Fatalf("%s accepted %s", name, body)
				}
			}
			if err := thinking.ValidateNativeClaudeModelRequest([]byte(`{"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}}`), info, thinking.ClaudeNativeRequestOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if ResolveModelInfo("anthropic/"+id, "custom", nil).Thinking != nil {
			t.Fatal("leaked into other provider")
		}
		override := ResolveModelInfo("anthropic/"+id, "claude", &registry.ThinkingSupport{Levels: []string{"low"}})
		if len(override.Thinking.Levels) != 1 {
			t.Fatal("override lost")
		}
	}
}
