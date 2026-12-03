package executor

import (
	"fmt"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/translator"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexExecutorCountTokensClaudeModelEstimates(t *testing.T) {
	exec := NewCodexExecutor(&config.Config{})
	for _, tc := range []struct {
		model string
		want  int64
	}{
		{"gpt-6.2-sol", 16},
		{"gpt-6-astra", 16},
		{"gpt-6", 16},
		{"gpt-5.6-sol", 16},
		{"gpt-4.1", 16},
		{"gpt-4o", 16},
		{"gpt-4", 24},
		{"gpt-60", 24},
	} {
		t.Run(tc.model, func(t *testing.T) {
			resp, errCount := exec.CountTokens(t.Context(), nil, cliproxyexecutor.Request{
				Model:   tc.model,
				Payload: []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"你好，世界！这是一个用于测试分词器的中文句子。"}]}`, tc.model)),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
			if errCount != nil {
				t.Fatal(errCount)
			}
			if got := gjson.GetBytes(resp.Payload, "input_tokens").Int(); got != tc.want {
				t.Errorf("input_tokens = %d, want %d", got, tc.want)
			}
		})
	}
}
