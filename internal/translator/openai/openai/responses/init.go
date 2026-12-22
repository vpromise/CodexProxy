package responses

import sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"

func init() {
	sdktranslator.Default().RegisterCheckedRequestContext(
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatOpenAI,
		convertResponsesChatCheckedContext,
		sdktranslator.ResponseTransform{
			Stream:    ConvertOpenAIChatCompletionsResponseToOpenAIResponses,
			NonStream: ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream,
		},
	)
}
