package chat_completions

import (
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterCheckedRequestContext(
		sdktranslator.FormatOpenAI,
		sdktranslator.FormatClaude,
		convertChatRequestChecked,
		sdktranslator.ResponseTransform{
			Stream:    ConvertClaudeResponseToOpenAI,
			NonStream: ConvertClaudeResponseToOpenAINonStream,
		},
	)
}
