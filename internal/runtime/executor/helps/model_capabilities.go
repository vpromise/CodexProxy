package helps

import (
	"maps"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// APIKeyModelIsCompat reports whether the selected API-key model enables
// compatibility handling for Claude thinking blocks.
func APIKeyModelIsCompat(req cliproxyexecutor.Request) bool {
	modelInfo, ok := cliproxyauth.ResolvedAPIKeyModelInfo(req)
	return ok && modelInfo != nil && modelInfo.IsCompat
}

const claudeCatalogModelKey = "cliproxy.claude_catalog_model"

// BindClaudeCatalogModel pins the selected account's model to this attempt.
// A static model must not inherit a different account's official capabilities.
// A retry on another account must not mutate the caller's shared metadata.
func BindClaudeCatalogModel(req cliproxyexecutor.Request, auth *cliproxyauth.Auth, model string) cliproxyexecutor.Request {
	reg := registry.GetGlobalRegistry()
	info := reg.GetModelInfoForClient(auth.ID, model)
	if prefix := strings.TrimSpace(auth.Prefix); info == nil && prefix != "" {
		info = reg.GetModelInfoForClient(auth.ID, prefix+"/"+model)
	}
	if info == nil {
		return req
	}
	info.ID = model
	metadata := make(map[string]any, len(req.Metadata)+1)
	maps.Copy(metadata, req.Metadata)
	metadata[claudeCatalogModelKey] = info
	req.Metadata = metadata
	return req
}

// ApplyRequestThinking prefers the model definition selected for this attempt.
func ApplyRequestThinking(body []byte, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, fromFormat, toFormat, provider string) ([]byte, error) {
	originalSource := opts.OriginalRequest
	if len(originalSource) == 0 {
		originalSource = req.Payload
	}
	summaryConfig := translatedRequestSummaryConfig(body, req.Payload, originalSource, req.Model, fromFormat, toFormat)
	if modelInfo, ok := cliproxyauth.ResolvedAPIKeyModelInfo(req); ok {
		return thinking.ApplyThinkingWithModelInfoAndSummary(body, originalSource, req.Model, fromFormat, toFormat, provider, modelInfo, summaryConfig)
	}
	if info, ok := req.Metadata[claudeCatalogModelKey].(*registry.ModelInfo); ok && info != nil {
		return thinking.ApplyThinkingWithModelInfoAndSummary(body, nil, req.Model, fromFormat, toFormat, provider, info, summaryConfig)
	}
	return thinking.ApplyThinkingWithSummary(body, req.Model, fromFormat, toFormat, provider, summaryConfig)
}

// ValidateFinalClaudeThinking validates the finished body without applying
// thinking again. A late payload model override must not inherit a different
// configured model's compatibility contract.
func ValidateFinalClaudeThinking(body []byte, req cliproxyexecutor.Request) error {
	model := gjson.GetBytes(body, "model").String()
	return thinking.ValidateClaudeModelRequest(body, claudeModelInfoForRequest(req, model))
}

// ValidateNativeClaudeRequest checks native fields using the effective upstream model.
func ValidateNativeClaudeRequest(body []byte, req cliproxyexecutor.Request, model string, opts thinking.ClaudeNativeRequestOptions) error {
	return thinking.ValidateNativeClaudeModelRequest(body, claudeModelInfoForRequest(req, model), opts)
}

func ClaudeModelUsesNativeContract(req cliproxyexecutor.Request, model string) bool {
	return thinking.ClaudeModelUsesNativeContract(claudeModelInfoForRequest(req, model))
}

func ClaudeModelChecksThinkingPrefix(req cliproxyexecutor.Request, model string) bool {
	return thinking.ClaudeModelChecksThinkingPrefix(claudeModelInfoForRequest(req, model))
}

func claudeModelInfoForRequest(req cliproxyexecutor.Request, model string) *registry.ModelInfo {
	finalModel := strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(model)).ModelName)
	var modelInfo *registry.ModelInfo
	if selectedInfo, ok := cliproxyauth.ResolvedAPIKeyModelInfo(req); ok {
		selectedModel := strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(selectedInfo.ID)).ModelName)
		if selectedModel == "" {
			selectedModel = strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(req.Model)).ModelName)
		}
		if selectedModel == finalModel {
			selectedCopy := *selectedInfo
			selectedCopy.ID = finalModel
			modelInfo = &selectedCopy
		}
	}
	if modelInfo == nil {
		if info, ok := req.Metadata[claudeCatalogModelKey].(*registry.ModelInfo); ok && info != nil && info.ID == finalModel {
			return info
		}
		modelInfo = registry.LookupModelInfo(finalModel, "claude")
	}
	return modelInfo
}
