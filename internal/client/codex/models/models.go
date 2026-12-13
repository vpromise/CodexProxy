// Package models builds model catalogs for official Codex clients.
package models

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
)

type codexClientModelsPayload struct {
	Models []map[string]any `json:"models"`
}

// ProvidersForModelFunc returns the providers registered for a model.
type ProvidersForModelFunc func(string) []string

var (
	codexClientModelTemplatesMu       sync.Mutex
	codexClientModelTemplatesLoaded   bool
	codexClientModelTemplatesRevision uint64
	codexClientModelTemplates         map[string]map[string]any
	codexClientDefaultTemplate        map[string]any
	codexClientModelTemplatesErr      error
)

var codexClientAllowedReasoningLevels = map[string]struct{}{
	"none":       {},
	"minimal":    {},
	"low":        {},
	"medium":     {},
	"high":       {},
	"xhigh":      {},
	"max":        {},
	"ultra":      {},
	"persistent": {},
}

var codexClientLegacyAllowedReasoningLevels = map[string]struct{}{
	"none":    {},
	"minimal": {},
	"low":     {},
	"medium":  {},
	"high":    {},
	"xhigh":   {},
}

// BuildResponse builds a Codex client model response from available models.
func BuildResponse(availableModels []map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool) map[string]any {
	return BuildResponseForClient(availableModels, providersForModel, optimizeMultiAgentV2, "")
}

// BuildResponseForClient builds a Codex client model response from available models
// tailored for a specific client version.
func BuildResponseForClient(availableModels []map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	return map[string]any{
		"models": buildCodexClientModels(availableModels, providersForModel, optimizeMultiAgentV2, clientVersion),
	}
}

// MarshalCompact encodes catalogs without expanding instruction text into HTML escapes.
func MarshalCompact(payload any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if errEncode := encoder.Encode(payload); errEncode != nil {
		return nil, errEncode
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func buildCodexClientModels(models []map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) []map[string]any {
	templates, defaultTemplate, err := loadCodexClientModelTemplates()
	if err != nil || defaultTemplate == nil {
		return nil
	}

	result := make([]map[string]any, 0, len(models))
	for _, model := range models {
		id := strings.TrimSpace(stringModelValue(model, "id"))
		if id == "" {
			continue
		}

		if template, ok := templates[id]; ok {
			entry := cloneCodexClientModelMap(template)
			applyCodexClientDisplayName(entry, model)
			applyCodexClientMaxContextLengthOverride(entry, model)
			applyCodexClientMaxTokens(entry, model)
			applyCodexClientSearchToolSupport(entry, id, true, providersForModel)
			applyCodexClientModalities(entry, id, model, providersForModel)
			applyCodexClientImageDetailSupport(entry, id, true, providersForModel)
			thinking, _ := model["thinking"].(*registry.ThinkingSupport)
			if thinking == nil {
				if info := registry.LookupModelInfo(id); info != nil {
					thinking = info.Thinking
				}
			}
			// A sparse registry entry can omit native capabilities. An
			// explicit thinking declaration, including an empty one, wins.
			if thinking == nil {
				if info := registry.LookupStaticModelInfo(id); info != nil {
					thinking = info.Thinking
				}
			}
			applyCodexClientModes(entry, thinking)
			sanitizeCodexClientReasoningMetadata(entry, clientVersion)
			applyCodexClientVisibilityOverride(entry, id)
			if optimizeMultiAgentV2 {
				entry["multi_agent_version"] = "v2"
			}
			result = append(result, entry)
			continue
		}

		entry := cloneCodexClientModelMap(defaultTemplate)
		applyCodexClientModelMetadata(entry, id, model, optimizeMultiAgentV2, clientVersion)
		applyCodexClientMaxTokens(entry, model)
		applyCodexClientSearchToolSupport(entry, id, false, providersForModel)
		applyCodexClientModalities(entry, id, model, providersForModel)
		applyCodexClientImageDetailSupport(entry, id, false, providersForModel)
		sanitizeCodexClientReasoningMetadata(entry, clientVersion)
		applyCodexClientVisibilityOverride(entry, id)
		result = append(result, entry)
	}

	applyCodexClientNonTemplatePriorities(result, templates)

	sort.SliceStable(result, func(i, j int) bool {
		return codexClientModelPriority(result[i]) < codexClientModelPriority(result[j])
	})

	return result
}

func maxCodexClientTemplatePriority(templates map[string]map[string]any) int {
	maxPriority := 0
	for _, template := range templates {
		priority := codexClientModelPriority(template)
		if priority > maxPriority {
			maxPriority = priority
		}
	}
	return maxPriority
}

func applyCodexClientNonTemplatePriorities(result []map[string]any, templates map[string]map[string]any) {
	if len(result) == 0 {
		return
	}

	basePriority := maxCodexClientTemplatePriority(templates)
	type nonTemplateEntry struct {
		index       int
		displayName string
		slug        string
	}

	pending := make([]nonTemplateEntry, 0)
	for index, entry := range result {
		slug := stringModelValue(entry, "slug")
		if _, ok := templates[slug]; ok {
			continue
		}
		displayName := stringModelValue(entry, "display_name")
		if displayName == "" {
			displayName = slug
		}
		pending = append(pending, nonTemplateEntry{
			index:       index,
			displayName: displayName,
			slug:        slug,
		})
	}

	sort.SliceStable(pending, func(i, j int) bool {
		left := strings.ToLower(pending[i].displayName)
		right := strings.ToLower(pending[j].displayName)
		if left == right {
			return pending[i].slug < pending[j].slug
		}
		return left < right
	})

	for rank, entry := range pending {
		result[entry.index]["priority"] = basePriority + 100*(rank+1)
	}
}

func loadCodexClientModelTemplates() (map[string]map[string]any, map[string]any, error) {
	raw, revision := registry.GetCodexClientModelsSnapshot()
	return loadCodexClientModelTemplatesSnapshot(raw, revision)
}

func loadCodexClientModelTemplatesSnapshot(raw []byte, revision uint64) (map[string]map[string]any, map[string]any, error) {
	codexClientModelTemplatesMu.Lock()
	defer codexClientModelTemplatesMu.Unlock()
	if codexClientModelTemplatesLoaded && codexClientModelTemplatesRevision == revision {
		return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
	}

	var payload codexClientModelsPayload
	err := json.Unmarshal(raw, &payload)
	var templates map[string]map[string]any
	var defaultTemplate map[string]any
	if err == nil {
		templates = make(map[string]map[string]any, len(payload.Models))
		for _, model := range payload.Models {
			slug := strings.TrimSpace(stringModelValue(model, "slug"))
			if slug == "" {
				continue
			}
			templates[slug] = cloneCodexClientModelMap(model)
			// Prefer the established template when present. Otherwise choose a
			// deterministic complete template from the validated remote catalog.
			defaultSlug := stringModelValue(defaultTemplate, "slug")
			if slug == "gpt-5.5" || (defaultSlug != "gpt-5.5" && (defaultTemplate == nil ||
				codexClientModelPriority(model) < codexClientModelPriority(defaultTemplate) ||
				(codexClientModelPriority(model) == codexClientModelPriority(defaultTemplate) && slug < defaultSlug))) {
				defaultTemplate = cloneCodexClientModelMap(model)
			}
		}
	}

	codexClientModelTemplatesLoaded = true
	codexClientModelTemplatesRevision = revision
	codexClientModelTemplates = templates
	codexClientDefaultTemplate = defaultTemplate
	codexClientModelTemplatesErr = err
	return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
}

func applyCodexClientDisplayName(entry map[string]any, model map[string]any) {
	if displayName := stringModelValue(model, "display_name"); displayName != "" {
		entry["display_name"] = displayName
	}
}

func applyCodexClientMaxContextLengthOverride(entry map[string]any, model map[string]any) {
	if maxContextLength := intModelValue(model, "max_context_length"); maxContextLength > 0 {
		entry["context_window"] = maxContextLength
		entry["max_context_window"] = maxContextLength
	}
}

func applyCodexClientMaxTokens(entry map[string]any, model map[string]any) {
	if maxCompletionTokens := intModelValue(model, "max_completion_tokens"); maxCompletionTokens > 0 {
		entry["max_tokens"] = maxCompletionTokens
	}
}

func applyCodexClientSearchToolSupport(entry map[string]any, id string, templateModel bool, providersForModel ProvidersForModelFunc) {
	supportsSearch, _ := entry["supports_search_tool"].(bool)
	if !supportsSearch {
		return
	}

	if !templateModel {
		entry["supports_search_tool"] = false
		return
	}

	if providersForModel == nil {
		return
	}

	providers := providersForModel(id)
	if len(providers) == 0 {
		entry["supports_search_tool"] = false
		return
	}
	for _, provider := range providers {
		if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
			entry["supports_search_tool"] = false
			return
		}
	}
}

func applyCodexClientModelMetadata(entry map[string]any, id string, model map[string]any, optimizeMultiAgentV2 bool, clientVersion string) {
	info := registry.LookupModelInfo(id)

	displayName := stringModelValue(model, "display_name")
	description := stringModelValue(model, "description")
	contextWindow := intModelValue(model, "context_length")

	if info != nil {
		if displayName == "" {
			displayName = strings.TrimSpace(info.DisplayName)
		}
		if info.Description != "" {
			description = info.Description
		}
		if info.ContextLength > 0 {
			contextWindow = info.ContextLength
		}
		if info.Type == registry.OpenAIImageModelType {
			entry["visibility"] = "hide"
			delete(entry, "input_modalities")
			delete(entry, "supports_image_detail_original")
		}
	}
	thinking, _ := model["thinking"].(*registry.ThinkingSupport)
	if thinking == nil && info != nil {
		thinking = info.Thinking
	}
	applyCodexClientThinkingMetadata(entry, thinking, clientVersion)

	if maxContextWindow := intModelValue(model, "max_context_length"); maxContextWindow > 0 {
		contextWindow = maxContextWindow
	}

	if displayName == "" {
		displayName = id
	}
	if description == "" {
		description = id
	}

	entry["slug"] = id
	entry["display_name"] = displayName
	entry["description"] = description
	entry["prefer_websockets"] = false
	if optimizeMultiAgentV2 {
		entry["multi_agent_version"] = "v2"
	}
	entry["service_tiers"] = []any{}
	// Keep required nullable options in the catalog without advertising capabilities.
	entry["apply_patch_tool_type"] = nil
	entry["upgrade"] = nil
	entry["availability_nux"] = nil

	if contextWindow > 0 {
		entry["context_window"] = contextWindow
		entry["max_context_window"] = contextWindow
	}

	if baseInstructions := stringModelValue(model, "base_instructions"); baseInstructions != "" {
		entry["base_instructions"] = baseInstructions
	}
	if plans, ok := model["available_in_plans"]; ok {
		entry["available_in_plans"] = cloneCodexClientModelValue(plans)
	}
}

func applyCodexClientVisibilityOverride(entry map[string]any, id string) {
	switch strings.TrimSpace(id) {
	case "gpt-image-1.5", "gpt-image-2":
		entry["visibility"] = "hide"
	}
}

// Original image detail is a Codex capability, not a consequence of accepting images.
func applyCodexClientImageDetailSupport(entry map[string]any, id string, templateModel bool, providersForModel ProvidersForModelFunc) {
	if _, exists := entry["supports_image_detail_original"]; !exists {
		return
	}
	if templateModel {
		// A catalog without provider metadata retains its native template contract.
		if providersForModel == nil {
			return
		}
		providers := providersForModel(id)
		pureCodex := len(providers) > 0
		for _, provider := range providers {
			if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
				pureCodex = false
				break
			}
		}
		if pureCodex {
			return
		}
	}
	entry["supports_image_detail_original"] = false
}

// Only advertise inputs that every route can receive. In particular, an
// undeclared route must not acquire audio from a shared client template.
func applyCodexClientModalities(entry map[string]any, id string, model map[string]any, providersForModel ProvidersForModelFunc) {
	raw, ok := entry["input_modalities"].([]any)
	if !ok {
		return // Hosted image endpoints have no message input.
	}
	var fallback []string
	for _, item := range raw {
		if value, ok := item.(string); ok && (value == "text" || value == "image") {
			fallback = append(fallback, value)
		}
	}
	providers := registry.GetGlobalRegistry().GetModelProviders(id)
	if providersForModel != nil {
		providers = providersForModel(id)
	}
	var common map[string]bool
	intersect := func(values []string) {
		current := make(map[string]bool, 3)
		for _, value := range values {
			key := strings.ToLower(strings.TrimSpace(value))
			if common == nil || common[key] {
				current[key] = true
			}
		}
		common = current
	}
	if explicit, ok := model["supportedInputModalities"].([]string); ok {
		intersect(explicit)
	} else if explicit, ok := model["supportedInputModalities"].([]any); ok {
		var values []string
		for _, value := range explicit {
			if v, ok := value.(string); ok {
				values = append(values, v)
			}
		}
		intersect(values)
	} else if len(providers) == 0 {
		if info := registry.LookupModelInfo(id); info != nil && len(info.SupportedInputModalities) > 0 {
			intersect(info.SupportedInputModalities)
		} else {
			intersect(fallback)
		}
	} else {
		for _, provider := range providers {
			provider = strings.TrimSpace(provider)
			var info *registry.ModelInfo
			if provider != "" {
				info = registry.GetGlobalRegistry().GetModelInfo(id, provider)
				if info == nil || len(info.SupportedInputModalities) == 0 {
					info = registry.LookupStaticModelInfoByChannel(id, provider)
				}
			}
			if info == nil || len(info.SupportedInputModalities) == 0 {
				intersect(fallback)
			} else {
				intersect(info.SupportedInputModalities)
			}
		}
	}
	modalities := make([]any, 0, 3)
	for _, kind := range []string{"text", "image", "audio"} {
		if common[kind] {
			modalities = append(modalities, kind)
		}
	}
	entry["input_modalities"] = modalities
	if !common["image"] {
		delete(entry, "supports_image_detail_original")
	}
}

func applyCodexClientThinkingMetadata(entry map[string]any, thinking *registry.ThinkingSupport, clientVersion string) {
	if thinking == nil {
		applyCodexClientModes(entry, nil)
		return
	}

	levels := make([]any, 0, len(thinking.Levels))
	defaultLevel := ""
	firstLevel := ""
	for _, rawLevel := range thinking.Levels {
		level := normalizeCodexClientReasoningLevel(rawLevel, clientVersion)
		if level == "" || level == "persistent" || level == "ultra" {
			continue
		}
		if firstLevel == "" {
			firstLevel = level
		}
		if (defaultLevel == "" && level != "none") || level == "medium" {
			defaultLevel = level
		}
		levels = append(levels, map[string]any{
			"effort":      level,
			"description": codexClientReasoningDescription(level),
		})
	}
	if len(levels) == 0 {
		entry["supported_reasoning_levels"] = levels
		delete(entry, "default_reasoning_level")
		return
	}
	if defaultLevel == "" {
		defaultLevel = firstLevel
	}

	entry["supported_reasoning_levels"] = levels
	entry["default_reasoning_level"] = defaultLevel
	applyCodexClientModes(entry, thinking)
}

// Preserve native descriptions and keep fallback templates from granting modes.
func applyCodexClientModes(entry map[string]any, thinking *registry.ThinkingSupport) {
	raw, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}
	declared := make(map[string]bool, 2)
	if thinking != nil {
		for _, mode := range thinking.Modes {
			declared[strings.ToLower(strings.TrimSpace(mode))] = true
		}
		// Older configurations listed ultra alongside ordinary levels.
		for _, level := range thinking.Levels {
			if strings.EqualFold(strings.TrimSpace(level), "ultra") {
				declared["ultra"] = true
			}
		}
	}
	levels := raw[:0]
	for _, item := range raw {
		preset, _ := item.(map[string]any)
		effort := strings.ToLower(stringModelValue(preset, "effort"))
		if effort == "ultra" || effort == "persistent" {
			if !declared[effort] {
				continue
			}
			delete(declared, effort)
		}
		levels = append(levels, item)
	}
	for _, mode := range []string{"ultra", "persistent"} {
		if declared[mode] && len(levels) > 0 {
			levels = append(levels, map[string]any{"effort": mode, "description": codexClientReasoningDescription(mode)})
		}
	}
	entry["supported_reasoning_levels"] = levels
}

func sanitizeCodexClientReasoningMetadata(entry map[string]any, clientVersion string) {
	rawLevels, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}

	levels := make([]any, 0, len(rawLevels))
	allowedDefaults := make(map[string]struct{}, len(rawLevels))
	firstDefault := ""
	for _, rawLevelEntry := range rawLevels {
		levelEntry, ok := rawLevelEntry.(map[string]any)
		if !ok {
			continue
		}
		level := normalizeCodexClientReasoningLevel(stringModelValue(levelEntry, "effort"), clientVersion)
		if level == "" {
			continue
		}
		if level == "persistent" {
			messages, _ := entry["model_messages"].(map[string]any)
			budget, _ := messages["persistent_turn_budget"].(map[string]any)
			if stringModelValue(messages, "persistent_instructions") == "" || intModelValue(budget, "budget_seconds") <= 0 {
				continue
			}
		}
		clonedEntry := cloneCodexClientModelMap(levelEntry)
		clonedEntry["effort"] = level
		levels = append(levels, clonedEntry)
		if level != "ultra" && level != "persistent" {
			allowedDefaults[level] = struct{}{}
			if firstDefault == "" {
				firstDefault = level
			}
		}
	}

	if firstDefault == "" {
		entry["supported_reasoning_levels"] = []any{}
		delete(entry, "default_reasoning_level")
		return
	}

	defaultLevel := normalizeCodexClientReasoningLevel(stringModelValue(entry, "default_reasoning_level"), clientVersion)
	if _, ok := allowedDefaults[defaultLevel]; !ok {
		defaultLevel = firstDefault
	}

	entry["supported_reasoning_levels"] = levels
	entry["default_reasoning_level"] = defaultLevel
}

func normalizeCodexClientReasoningLevel(rawLevel string, clientVersion string) string {
	level := strings.ToLower(strings.TrimSpace(rawLevel))
	if level == "persistent" {
		if cmp, ok := compareDottedVersions(clientVersion, "0.177.0"); !ok || cmp < 0 {
			return ""
		}
	}
	if !supportsExtendedReasoningLevels(clientVersion) {
		if _, ok := codexClientLegacyAllowedReasoningLevels[level]; !ok {
			return ""
		}
		return level
	}
	if _, ok := codexClientAllowedReasoningLevels[level]; !ok {
		return ""
	}
	return level
}

// supportsExtendedReasoningLevels reports whether the given clientVersion supports
// extended reasoning effort levels ("max" and "ultra"), which require Codex CLI >= 0.144.0.
// If the version is empty or unparseable, it returns true to preserve modern features.
func supportsExtendedReasoningLevels(clientVersion string) bool {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		return true
	}
	cmp, ok := compareDottedVersions(clientVersion, "0.144.0")
	if !ok {
		return true
	}
	return cmp >= 0
}

func parseDottedVersion(version string) []int64 {
	version = strings.TrimSpace(version)
	if strings.HasPrefix(version, "v") || strings.HasPrefix(version, "V") {
		version = version[1:]
	}
	if idx := strings.IndexAny(version, "-+"); idx != -1 {
		version = version[:idx]
	}
	parts := strings.Split(version, ".")
	nums := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		num, errParse := strconv.ParseInt(part, 10, 64)
		if errParse != nil || num < 0 {
			return nil
		}
		nums = append(nums, num)
	}
	return nums
}

func compareDottedVersions(a, b string) (int, bool) {
	numsA := parseDottedVersion(a)
	numsB := parseDottedVersion(b)
	if len(numsA) == 0 || len(numsB) == 0 {
		return 0, false
	}
	maxLen := len(numsA)
	if len(numsB) > maxLen {
		maxLen = len(numsB)
	}
	for i := 0; i < maxLen; i++ {
		var valA, valB int64
		if i < len(numsA) {
			valA = numsA[i]
		}
		if i < len(numsB) {
			valB = numsB[i]
		}
		if valA < valB {
			return -1, true
		}
		if valA > valB {
			return 1, true
		}
	}
	return 0, true
}

func codexClientReasoningDescription(level string) string {
	switch level {
	case "none":
		return "No reasoning"
	case "minimal":
		return "Fastest responses with minimal reasoning"
	case "low":
		return "Fast responses with lighter reasoning"
	case "medium":
		return "Balances speed and reasoning depth for everyday tasks"
	case "high":
		return "Greater reasoning depth for complex problems"
	case "xhigh":
		return "Extra high reasoning depth for complex problems"
	case "max":
		return "Maximum available reasoning depth for complex problems"
	case "ultra":
		return "Maximum reasoning with automatic task delegation"
	case "persistent":
		return "Keep working on long-running tasks"
	default:
		return level
	}
}

func codexClientModelPriority(model map[string]any) int {
	if priority, ok := model["priority"].(int); ok {
		return priority
	}
	if priority, ok := model["priority"].(float64); ok {
		return int(priority)
	}
	return 100
}

func stringModelValue(model map[string]any, key string) string {
	if model == nil {
		return ""
	}
	value, ok := model[key]
	if !ok {
		return ""
	}
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func intModelValue(model map[string]any, key string) int {
	if model == nil {
		return 0
	}
	switch value := model[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func cloneCodexClientModelMap(model map[string]any) map[string]any {
	if model == nil {
		return nil
	}
	cloned := make(map[string]any, len(model))
	for key, value := range model {
		cloned[key] = cloneCodexClientModelValue(value)
	}
	return cloned
}

func cloneCodexClientModelValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneCodexClientModelMap(typed)
	case []any:
		cloned := make([]any, len(typed))
		for i, entry := range typed {
			cloned[i] = cloneCodexClientModelValue(entry)
		}
		return cloned
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}
