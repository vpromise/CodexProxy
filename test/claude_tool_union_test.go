package test

import (
	"testing"

	_ "github.com/router-for-me/CLIProxyAPI/v7/internal/translator"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestClaudeToolAlternativesFromOpenAIRequests(t *testing.T) {
	const parameters = `{"oneOf":[{"properties":{"action":{"const":"read"}}},{"properties":{"action":{"const":"write"}}}]}`
	for _, tc := range []struct {
		format  sdktranslator.Format
		request string
	}{
		{sdktranslator.FormatOpenAI, `{"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"change","parameters":` + parameters + `}}]}`},
		{sdktranslator.FormatOpenAIResponse, `{"input":"hello","tools":[{"type":"function","name":"change","parameters":` + parameters + `}]}`},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			out, err := sdktranslator.TranslateRequestChecked(tc.format, sdktranslator.FormatClaude, "claude-test", []byte(tc.request), false)
			if err != nil {
				t.Fatal(err)
			}
			if got := gjson.GetBytes(out, "tools.0.input_schema.properties.action.enum").Raw; got != `["read","write"]` {
				t.Fatalf("action enum = %s", got)
			}
		})
	}
}
