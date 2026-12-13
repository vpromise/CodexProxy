package responses

import (
	"encoding/base64"
	"strconv"
	"strings"
	"unicode/utf16"

	log "github.com/sirupsen/logrus"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v7/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertOpenAIResponsesRequestToClaude transforms an OpenAI Responses API request
// into a Claude Messages API request using only gjson/sjson for JSON handling.
// It supports:
//   - instructions, input[].role==system and input[].role==developer -> separate
//     top-level system blocks, in source order
//   - input[].type==message with input_text/output_text -> user/assistant messages
//   - function_call/custom_tool_call -> assistant tool_use
//   - function_call_output/custom_tool_call_output -> user tool_result
//   - top-level tools and input[].additional_tools -> Claude tools[].input_schema
//   - max_output_tokens -> max_tokens
//   - stream passthrough via parameter
func ConvertOpenAIResponsesRequestToClaude(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertOpenAIResponsesRequestToClaude(modelName, inputRawJSON, stream, false, nil)
}

// ConvertOpenAIResponsesRequestToClaudeWithCompat preserves reasoning items
// whose encrypted content is empty for configured compatibility endpoints.
func ConvertOpenAIResponsesRequestToClaudeWithCompat(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertOpenAIResponsesRequestToClaude(modelName, inputRawJSON, stream, true, nil)
}

func convertOpenAIResponsesRequestToClaude(modelName string, inputRawJSON []byte, stream, preserveEmptyThinkingBlocks bool, drops *common.UserTurnDrops) []byte {
	rawJSON := normalizeCodexAgentMessages(inputRawJSON)

	userID := common.DeriveClaudeUserID(rawJSON)

	// Base Claude message payload
	out := []byte(`{"model":"","max_tokens":32000,"messages":[],"metadata":{}}`)
	out, _ = sjson.SetBytes(out, "max_tokens", defaultClaudeResponsesOutputLimit(modelName))
	out, _ = sjson.SetBytes(out, "metadata.user_id", userID)

	root := gjson.ParseBytes(rawJSON)

	// Convert OpenAI Responses reasoning.effort to Claude thinking config.
	if v := root.Get("reasoning.effort"); v.Exists() {
		effort := strings.ToLower(strings.TrimSpace(v.String()))
		if effort != "" {
			mi := registry.LookupModelInfo(modelName, "claude")
			supportsAdaptive := mi != nil && mi.Thinking != nil && len(mi.Thinking.Levels) > 0
			supportsMax := supportsAdaptive && thinking.HasLevel(mi.Thinking.Levels, string(thinking.LevelMax))

			// Claude 4.6 supports adaptive thinking with output_config.effort.
			// MapToClaudeEffort normalizes levels (e.g. minimal→low, xhigh→high) to avoid
			// validation errors since validate treats same-provider unsupported levels as errors.
			if supportsAdaptive {
				switch effort {
				case "none":
					out, _ = sjson.SetBytes(out, "thinking.type", "disabled")
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.DeleteBytes(out, "output_config.effort")
				case "auto":
					out, _ = sjson.SetBytes(out, "thinking.type", "adaptive")
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.DeleteBytes(out, "output_config.effort")
				default:
					if mapped, ok := thinking.MapToClaudeEffort(effort, supportsMax); ok {
						effort = mapped
					}
					out, _ = sjson.SetBytes(out, "thinking.type", "adaptive")
					out, _ = sjson.DeleteBytes(out, "thinking.budget_tokens")
					out, _ = sjson.SetBytes(out, "output_config.effort", effort)
				}
			} else {
				// Legacy/manual thinking (budget_tokens).
				budget, ok := thinking.ConvertLevelToBudget(effort)
				if ok {
					switch budget {
					case 0:
						out, _ = sjson.SetBytes(out, "thinking.type", "disabled")
					case -1:
						out, _ = sjson.SetBytes(out, "thinking.type", "enabled")
					default:
						if budget > 0 {
							out, _ = sjson.SetBytes(out, "thinking.type", "enabled")
							out, _ = sjson.SetBytes(out, "thinking.budget_tokens", budget)
						}
					}
				}
			}
		}
	}

	// Model
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Max tokens
	if mot := root.Get("max_output_tokens"); mot.Exists() && mot.Type != gjson.Null {
		out, _ = sjson.SetBytes(out, "max_tokens", mot.Int())
	}

	// Stream
	out, _ = sjson.SetBytes(out, "stream", stream)

	// Service Tier -> Speed
	if st := root.Get("service_tier"); st.Type == gjson.String && st.String() == "priority" {
		out, _ = sjson.SetBytes(out, "speed", "fast")
	}

	// System-level inputs become canonical top-level Claude system blocks in
	// source order: instructions first, then every input item whose role is
	// system or developer. Each source block stays a separate Claude block and
	// keeps operator authority; the Claude executor decides the final placement
	// (mid-conversation role=system messages, or system reminders on legacy
	// models), so this layer must not merge, trim or downgrade them to user text.
	messageCapacity := root.Get("input.#").Int()
	if messageCapacity == 0 && root.Get("input").Type == gjson.String {
		messageCapacity = 1
	}
	messageBlocks := common.NewRawArrayItems(messageCapacity)
	systemBlocks := make([][]byte, 0, 4)
	appendSystemText := func(text string, cacheSource gjson.Result) {
		if strings.TrimSpace(text) == "" {
			return
		}
		block := []byte(`{"type":"text","text":""}`)
		block, _ = sjson.SetBytes(block, "text", text)
		if cacheSource.Exists() {
			block = common.AttachCacheControl(block, cacheSource)
		}
		systemBlocks = append(systemBlocks, block)
	}
	if instr := root.Get("instructions"); instr.Type == gjson.String {
		appendSystemText(instr.String(), gjson.Result{})
	}
	if input := root.Get("input"); input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			if !isResponsesSystemLevelRole(item.Get("role").String()) {
				return true
			}
			startIdx := len(systemBlocks)
			content := item.Get("content")
			if content.Type == gjson.String {
				appendSystemText(content.String(), gjson.Result{})
			} else if content.IsArray() {
				content.ForEach(func(_, part gjson.Result) bool {
					switch part.Get("type").String() {
					case "input_text", "output_text", "text":
						txt := part.Get("text").String()
						if strings.TrimSpace(txt) == "" {
							if part.Get("cache_control").Exists() && len(systemBlocks) > startIdx {
								prevIdx := len(systemBlocks) - 1
								if !gjson.GetBytes(systemBlocks[prevIdx], "cache_control").Exists() {
									systemBlocks[prevIdx] = common.AttachCacheControl(systemBlocks[prevIdx], part)
								}
							}
							return true
						}
						appendSystemText(txt, part)
					default:
						if block := responsesSystemUnsupportedBlock(part); len(block) > 0 {
							systemBlocks = append(systemBlocks, block)
						}
					}
					return true
				})
			}
			// Item-level cache_control applies to the last block this item produced.
			if item.Get("cache_control").Exists() && len(systemBlocks) > startIdx {
				lastIdx := len(systemBlocks) - 1
				if !gjson.GetBytes(systemBlocks[lastIdx], "cache_control").Exists() {
					systemBlocks[lastIdx] = common.AttachCacheControl(systemBlocks[lastIdx], item)
				}
			}
			return true
		})
	}

	names := buildClaudeToolNames(root)

	// input array processing
	var pendingRole string
	var pendingParts [][]byte
	var pendingToolUseParts [][]byte
	appendMessage := func(msg []byte) {
		messageBlocks = append(messageBlocks, msg)
	}
	flushPendingMessage := func() {
		if pendingRole == "" {
			return
		}

		parts := pendingParts
		if pendingRole == "assistant" && len(pendingToolUseParts) > 0 {
			combined := make([][]byte, 0, len(pendingParts)+len(pendingToolUseParts)+1)
			combined = append(combined, pendingParts...)
			if separator := claudeThinkingSeparatorForToolUse(pendingParts); separator != nil {
				combined = append(combined, separator)
			}
			combined = append(combined, pendingToolUseParts...)
			parts = combined
		}
		if len(parts) > 0 {
			msg := []byte(`{"role":"","content":[]}`)
			msg, _ = sjson.SetBytes(msg, "role", pendingRole)
			if len(parts) == 1 {
				part := gjson.ParseBytes(parts[0])
				if part.Get("type").String() == "text" && !part.Get("cache_control").Exists() && !part.Get("citations").Exists() {
					msg, _ = sjson.SetBytes(msg, "content", part.Get("text").String())
				} else {
					msg, _ = sjson.SetRawBytes(msg, "content", common.JoinRawArray(parts))
				}
			} else {
				msg, _ = sjson.SetRawBytes(msg, "content", common.JoinRawArray(parts))
			}
			appendMessage(msg)
		}

		pendingRole = ""
		pendingParts = nil
		pendingToolUseParts = nil
	}
	appendParts := func(role string, parts ...[]byte) {
		if role == "" || len(parts) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != role {
			flushPendingMessage()
		}
		pendingRole = role
		pendingParts = append(pendingParts, parts...)
	}
	appendToolUse := func(toolUse []byte) {
		if len(toolUse) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"
		pendingToolUseParts = append(pendingToolUseParts, toolUse)
	}
	appendReasoning := func(reasoningPart []byte) {
		if len(reasoningPart) == 0 {
			return
		}
		if pendingRole != "" && pendingRole != "assistant" {
			flushPendingMessage()
		}
		pendingRole = "assistant"

		// Client tool calls normally stay at the end of an assistant message, but
		// a later reasoning item makes them a real separator between thinking blocks.
		if len(pendingToolUseParts) > 0 {
			pendingParts = append(pendingParts, pendingToolUseParts...)
			pendingToolUseParts = nil
		}

		currentType := gjson.GetBytes(reasoningPart, "type").String()
		if currentType == "thinking" && len(pendingParts) > 0 {
			lastIdx := len(pendingParts) - 1
			if gjson.GetBytes(pendingParts[lastIdx], "type").String() == "thinking" {
				pendingParts[lastIdx] = reasoningPart
				return
			}
		}
		pendingParts = append(pendingParts, reasoningPart)
	}

	lastToolResult := map[string]gjson.Result{}
	reservedToolIDs := map[string]struct{}{}
	if input := root.Get("input"); input.Exists() && input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			switch item.Get("type").String() {
			case "function_call", "custom_tool_call":
				rawID := item.Get("call_id").String()
				if rawID != "" && util.SanitizeClaudeToolID(rawID) == rawID {
					reservedToolIDs[rawID] = struct{}{}
				}
			case "function_call_output", "custom_tool_call_output":
				rawID := item.Get("call_id").String()
				if rawID != "" {
					lastToolResult[rawID] = item
				}
			}
			return true
		})
	}
	emittedToolResults := map[string]struct{}{}
	emittedRawToolUses := map[string]string{}
	usedToolIDs := map[string]struct{}{}
	nextToolIDSuffix := map[string]int{}
	allocateToolID := func(rawID string) string {
		sourceID := rawID
		if sourceID == "" {
			sourceID = common.GenerateClaudeToolCallID()
		}
		base := util.SanitizeClaudeToolID(sourceID)
		id := base
		for {
			_, used := usedToolIDs[id]
			_, reserved := reservedToolIDs[id]
			if !used && (!reserved || id == rawID) {
				break
			}
			nextToolIDSuffix[base]++
			id = base + "_" + strconv.Itoa(nextToolIDSuffix[base]+1)
		}
		usedToolIDs[id] = struct{}{}
		if rawID != "" {
			emittedRawToolUses[rawID] = id
		}
		return id
	}
	if input := root.Get("input"); input.Type == gjson.String && strings.TrimSpace(input.String()) != "" {
		part := []byte(`{"type":"text","text":""}`)
		part, _ = sjson.SetBytes(part, "text", input.String())
		appendParts("user", part)
	}

	if input := root.Get("input"); input.Exists() && input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			// System-level items already became top-level system blocks.
			if isResponsesSystemLevelRole(item.Get("role").String()) {
				return true
			}
			typ := item.Get("type").String()
			if typ == "" && item.Get("role").String() != "" {
				typ = "message"
			}
			switch typ {
			case "message":
				// Determine role and construct Claude-compatible content parts.
				var role string
				var partsJSON [][]byte
				var droppedPart string
				attachCacheControlToPrecedingPart := func(src gjson.Result) {
					if !src.Get("cache_control").Exists() || len(partsJSON) == 0 {
						return
					}
					prevIdx := len(partsJSON) - 1
					if !gjson.GetBytes(partsJSON[prevIdx], "cache_control").Exists() {
						partsJSON[prevIdx] = common.AttachCacheControl(partsJSON[prevIdx], src)
					}
				}
				if parts := item.Get("content"); parts.Exists() && parts.IsArray() {
					parts.ForEach(func(_, part gjson.Result) bool {
						ptype := part.Get("type").String()
						before := len(partsJSON)
						switch ptype {
						case "input_text", "output_text":
							if t := part.Get("text"); t.Exists() {
								txt := t.String()
								if strings.TrimSpace(txt) != "" {
									contentPart := []byte(`{"type":"text","text":""}`)
									contentPart, _ = sjson.SetBytes(contentPart, "text", txt)
									contentPart = attachClaudeCitations(contentPart, part.Get("annotations"))
									contentPart = common.AttachCacheControl(contentPart, part)
									partsJSON = append(partsJSON, contentPart)
								} else {
									attachCacheControlToPrecedingPart(part)
								}
							}
							if ptype == "input_text" {
								role = "user"
							} else {
								role = "assistant"
							}
						case "refusal":
							// Claude has no refusal block; the text keeps the turn intact.
							if t := part.Get("refusal"); t.Exists() {
								txt := t.String()
								if strings.TrimSpace(txt) != "" {
									contentPart := []byte(`{"type":"text","text":""}`)
									contentPart, _ = sjson.SetBytes(contentPart, "text", txt)
									contentPart = common.AttachCacheControl(contentPart, part)
									partsJSON = append(partsJSON, contentPart)
								} else {
									attachCacheControlToPrecedingPart(part)
								}
							}
							role = "assistant"
						case "input_image":
							url := part.Get("image_url").String()
							if url == "" {
								url = part.Get("url").String()
							}
							if url != "" {
								var contentPart []byte
								if strings.HasPrefix(url, "data:") {
									trimmed := strings.TrimPrefix(url, "data:")
									mediaAndData := strings.SplitN(trimmed, ";base64,", 2)
									mediaType := "application/octet-stream"
									data := ""
									if len(mediaAndData) == 2 {
										if mediaAndData[0] != "" {
											mediaType = mediaAndData[0]
										}
										data = mediaAndData[1]
									}
									if data != "" {
										contentPart = []byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`)
										contentPart, _ = sjson.SetBytes(contentPart, "source.media_type", mediaType)
										contentPart, _ = sjson.SetBytes(contentPart, "source.data", data)
									}
								} else {
									contentPart = []byte(`{"type":"image","source":{"type":"url","url":""}}`)
									contentPart, _ = sjson.SetBytes(contentPart, "source.url", url)
								}
								if len(contentPart) > 0 {
									contentPart = common.AttachCacheControl(contentPart, part)
									partsJSON = append(partsJSON, contentPart)
									if role == "" {
										role = "user"
									}
								}
							}
						case "input_file":
							if contentPart := convertResponsesContentPartToClaude(part); len(contentPart) > 0 {
								contentPart = common.AttachCacheControl(contentPart, part)
								partsJSON = append(partsJSON, contentPart)
								if role == "" {
									role = "user"
								}
							}
						}
						if common.IsAttachmentPart(ptype) && len(partsJSON) == before && droppedPart == "" {
							droppedPart = ptype
						}
						return true
					})
				} else if parts.Type == gjson.String && strings.TrimSpace(parts.String()) != "" {
					contentPart := []byte(`{"type":"text","text":""}`)
					contentPart, _ = sjson.SetBytes(contentPart, "text", parts.String())
					partsJSON = append(partsJSON, contentPart)
				}

				// Fallback to given role if content types not decisive
				if role == "" {
					r := item.Get("role").String()
					switch r {
					case "user", "assistant":
						role = r
					default:
						role = "user"
					}
				}

				if role == "user" {
					drops.Drop(droppedPart)
					drops.EndTurn(common.CountSendableParts(partsJSON))
				}

				if len(partsJSON) > 0 {
					lastIdx := len(partsJSON) - 1
					if !gjson.GetBytes(partsJSON[lastIdx], "cache_control").Exists() {
						partsJSON[lastIdx] = common.AttachCacheControl(partsJSON[lastIdx], item)
					}
					appendParts(role, partsJSON...)
				}

			case "web_search_call":
				// Rebuild the Claude server-side search pair so the replayed turn
				// still shows the search and its hits.
				if blocks := convertResponsesWebSearchCallToClaudeBlocks(item); len(blocks) > 0 {
					appendParts("assistant", blocks...)
				}

			case "reasoning":
				appendReasoning(convertResponsesReasoningToClaudeThinking(item, preserveEmptyThinkingBlocks))

			case "function_call", "custom_tool_call":
				// Map to assistant tool_use. Freeform custom input is wrapped in an
				// object because Claude tool_use input must be a JSON object.
				rawCallID := item.Get("call_id").String()
				callID := allocateToolID(rawCallID)
				name := item.Get("name").String()
				if namespaceName := strings.TrimSpace(item.Get("namespace").String()); namespaceName != "" {
					// Rebuild the qualified name emitted by the previous Responses turn.
					name = qualifyResponsesNamespaceToolName(namespaceName, name)
				} else {
					name = names.resolveBare(name)
				}
				isCustomToolCall := typ == "custom_tool_call"

				toolUse := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
				toolUse, _ = sjson.SetBytes(toolUse, "id", callID)
				toolUse, _ = sjson.SetBytes(toolUse, "name", names.claudeName(name))
				if isCustomToolCall {
					toolUse, _ = sjson.SetBytes(toolUse, "input.input", item.Get("input").String())
				} else {
					argsStr := item.Get("arguments").String()
					if argsStr != "" && gjson.Valid(argsStr) {
						argsJSON := gjson.Parse(argsStr)
						if argsJSON.IsObject() {
							toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte(argsJSON.Raw))
						}
					}
				}

				appendToolUse(toolUse)

			case "function_call_output", "custom_tool_call_output":
				// Map to user tool_result
				rawID := item.Get("call_id").String()
				if rawID != "" {
					if _, exists := emittedToolResults[rawID]; exists {
						return true
					}
					emittedToolResults[rawID] = struct{}{}
				}
				outputItem := item
				if rawID != "" {
					if lastItem, exists := lastToolResult[rawID]; exists {
						outputItem = lastItem
					}
				}
				output := outputItem.Get("output")
				// Pair explicit raw IDs only. Standalone delegation context must not
				// become an orphan result or consume another pending tool call.
				callID, paired := emittedRawToolUses[rawID]
				if !paired {
					appendParts("user", convertResponsesStandaloneToolOutputToClaudeText(output)...)
					return true
				}
				toolResult := []byte(`{"type":"tool_result","tool_use_id":"","content":""}`)
				toolResult, _ = sjson.SetBytes(toolResult, "tool_use_id", callID)
				toolResult, cacheControl := applyResponsesToolResultContent(toolResult, output)
				if !cacheControl.Exists() {
					cacheControl = responsesToolResultCacheControl(outputItem)
				}
				if cacheControl.Exists() {
					// Claude accepts the marker on tool_result, outside its content.
					toolResult, _ = sjson.SetRawBytes(toolResult, "cache_control", []byte(cacheControl.Raw))
				}
				if strings.EqualFold(strings.TrimSpace(outputItem.Get("status").String()), "incomplete") {
					toolResult, _ = sjson.SetBytes(toolResult, "is_error", true)
				}

				appendParts("user", toolResult)

			default:
				// Reachability guard: Claude only ever receives the item types this
				// switch handles. A new one means the client gained a capability
				// whose Claude counterpart still has to be decided, so make the gap
				// visible instead of dropping the turn content in silence.
				if typ := item.Get("type").String(); typ != "" {
					log.Debugf("responses->claude: unmapped input item type %q", typ)
				}
			}
			return true
		})
	}
	flushPendingMessage()
	messageBlocks = stripUnbackedClaudeWebSearchCitations(messageBlocks)

	hadMessages := len(messageBlocks) > 0
	if !preserveEmptyThinkingBlocks {
		messageBlocks = stripTrailingClaudeThinkingBlocks(messageBlocks)
	}
	// Complete interrupted tool turns before checking assistant-prefill support.
	messageBlocks = repairClaudeToolPairing(messageBlocks)
	if !preserveEmptyThinkingBlocks {
		messageBlocks = dropUnsupportedClaudeAssistantPrefill(modelName, messageBlocks)
	}
	// Preserve a minimal conversational turn for system-only inputs or when messages became empty
	// so downstream validation still sees a Claude-shaped request.
	formatResult := root.Get("text.format")
	if !formatResult.Exists() {
		formatResult = root.Get("response_format")
	}
	if schema, ok := common.ClaudeOutputFormatSchema(modelName, formatResult); ok {
		out, _ = sjson.SetBytes(out, "output_config.format.type", "json_schema")
		out, _ = sjson.SetRawBytes(out, "output_config.format.schema", []byte(schema.Raw))
		appendSystemText(common.BuildClaudeOutputFormatDescription(formatResult), gjson.Result{})
	}

	if len(messageBlocks) == 0 && (len(systemBlocks) > 0 || hadMessages) {
		messageBlocks = append(messageBlocks, []byte(`{"role":"user","content":[{"type":"text","text":""}]}`))
	}
	out = common.SetRawArrayItems(out, "messages", messageBlocks)
	if len(systemBlocks) > 0 {
		out, _ = sjson.SetRawBytes(out, "system", common.JoinRawArray(systemBlocks))
	}

	includedToolNames := map[string]struct{}{}
	toolNameMap := map[string]string{}

	// Responses Lite puts tool definitions in input[].additional_tools. Select
	// one winner for each final name, while keeping the original order for the
	// tools that survive conversion.
	var toolItems [][]byte
	winners := responsesToolWinners(root)
	for _, descriptor := range responsesToolDescriptors(root) {
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order {
			continue
		}
		tJSON, ok := convertResponsesToolDescriptorToClaude(descriptor, names.claudeName(descriptor.name))
		if !ok {
			continue
		}
		toolName := gjson.GetBytes(tJSON, "name").String()
		if toolName != "" {
			includedToolNames[descriptor.name] = struct{}{}
			includedToolNames[toolName] = struct{}{}
		}
		toolItems = append(toolItems, tJSON)
	}
	toolNameMap = responsesToolNameMap(root, includedToolNames)
	if len(toolItems) > 0 {
		out, _ = sjson.SetRawBytes(out, "tools", common.JoinRawArray(toolItems))
	}

	// Map tool_choice similar to Chat Completions translator (optional in docs, safe to handle)
	toolChoiceNone := false
	forcedToolFilteredOut := false
	if toolChoice := root.Get("tool_choice"); toolChoice.Exists() {
		switch toolChoice.Type {
		case gjson.String:
			switch toolChoice.String() {
			case "auto":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto"}`))
			case "none":
				toolChoiceNone = true
			case "required":
				if len(includedToolNames) > 0 {
					out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"any"}`))
				} else {
					forcedToolFilteredOut = true
				}
			}
		case gjson.JSON:
			choiceType := strings.TrimSpace(toolChoice.Get("type").String())
			if choiceType == "none" {
				toolChoiceNone = true
			} else if choiceType == "function" || choiceType == "custom" {
				fn := toolChoice.Get("function.name").String()
				if fn == "" {
					fn = toolChoice.Get("custom.name").String()
				}
				if fn == "" {
					fn = toolChoice.Get("name").String()
				}
				namespaceName := toolChoice.Get("namespace").String()
				if namespaceName == "" {
					namespaceName = toolChoice.Get("function.namespace").String()
				}
				if namespaceName == "" {
					namespaceName = toolChoice.Get("custom.namespace").String()
				}
				if namespaceName != "" {
					fn = qualifyResponsesNamespaceToolName(namespaceName, fn)
				}
				if mappedName := toolNameMap[fn]; mappedName != "" {
					fn = mappedName
				}
				if _, ok := includedToolNames[fn]; ok {
					toolChoiceJSON := []byte(`{"name":"","type":"tool"}`)
					toolChoiceJSON, _ = sjson.SetBytes(toolChoiceJSON, "name", names.claudeName(fn))
					out, _ = sjson.SetRawBytes(out, "tool_choice", toolChoiceJSON)
				} else {
					forcedToolFilteredOut = true
				}
			} else if choiceType != "" && choiceType != "auto" {
				if _, ok := includedToolNames[choiceType]; !ok {
					forcedToolFilteredOut = true
				}
			}
		default:

		}
	}

	if toolChoiceNone && len(toolItems) > 0 {
		out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
	}

	// parallel_tool_calls=false maps to Anthropic's disable_parallel_tool_use,
	// mirroring the Chat Completions translator. It is not added when the
	// effective choice is none, when no tool survived conversion, or when a
	// forced tool was filtered out (no tool_choice was produced for it).
	if parallelToolCalls := root.Get("parallel_tool_calls"); parallelToolCalls.Type == gjson.False && !toolChoiceNone && !forcedToolFilteredOut && len(toolItems) > 0 {
		if choice := gjson.GetBytes(out, "tool_choice"); choice.Exists() {
			if choice.Get("type").String() != "none" {
				out, _ = sjson.SetBytes(out, "tool_choice.disable_parallel_tool_use", true)
			}
		} else {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto","disable_parallel_tool_use":true}`))
		}
	}

	return out
}

// isResponsesSystemLevelRole reports whether an input item carries system-level
// authority. The Responses API ranks developer and system instructions above
// user content, so both map to Claude's system slot rather than a user turn.
func isResponsesSystemLevelRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return true
	default:
		return false
	}
}

// dropUnsupportedClaudeAssistantPrefill removes a trailing assistant message for
// Claude model families that reject assistant message prefill (e.g., Fable,
// Opus 5, Sonnet 4.6, Haiku 5.5).
func dropUnsupportedClaudeAssistantPrefill(modelName string, messages [][]byte) [][]byte {
	if !claudeModelRejectsAssistantPrefill(modelName) || len(messages) == 0 {
		return messages
	}
	last := gjson.ParseBytes(messages[len(messages)-1])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	return messages[:len(messages)-1]
}

// stripTrailingClaudeThinkingBlocks removes trailing thinking and
// redacted_thinking blocks from the final assistant message. Anthropic rejects
// requests whose final assistant content block is thinking. If no content
// blocks remain after stripping, the assistant message itself is dropped.
func stripTrailingClaudeThinkingBlocks(messages [][]byte) [][]byte {
	if len(messages) == 0 {
		return messages
	}
	lastIdx := len(messages) - 1
	last := gjson.ParseBytes(messages[lastIdx])
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return messages
	}
	content := last.Get("content")
	if !content.IsArray() {
		return messages
	}
	parts := content.Array()
	end := len(parts)
	for end > 0 {
		partType := strings.TrimSpace(parts[end-1].Get("type").String())
		if partType == "thinking" || partType == "redacted_thinking" {
			end--
		} else {
			break
		}
	}
	if end == len(parts) {
		return messages
	}
	if end == 0 {
		return messages[:lastIdx]
	}
	remainingParts := make([][]byte, end)
	for i := 0; i < end; i++ {
		remainingParts[i] = []byte(parts[i].Raw)
	}
	var updatedMsg []byte
	if end == 1 {
		part := parts[0]
		if part.Get("type").String() == "text" && !part.Get("cache_control").Exists() && !part.Get("citations").Exists() {
			updatedMsg, _ = sjson.SetBytes(messages[lastIdx], "content", part.Get("text").String())
		} else {
			updatedMsg, _ = sjson.SetRawBytes(messages[lastIdx], "content", common.JoinRawArray(remainingParts))
		}
	} else {
		updatedMsg, _ = sjson.SetRawBytes(messages[lastIdx], "content", common.JoinRawArray(remainingParts))
	}
	messages[lastIdx] = updatedMsg
	return messages
}

// claudeModelRejectsAssistantPrefill reports whether a Claude model family
// disallows trailing assistant prefill in its conversation history.
func claudeModelRejectsAssistantPrefill(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelName))
	// Provider namespaces are not part of the model family.
	if index := strings.LastIndexByte(normalized, '/'); index >= 0 {
		normalized = normalized[index+1:]
	}
	normalized = strings.TrimPrefix(normalized, "claude-")
	tokens := strings.Split(strings.ReplaceAll(normalized, ".", "-"), "-")
	if tokens[0] == "fable" {
		return true
	}
	if len(tokens) < 2 || (tokens[0] != "opus" && tokens[0] != "sonnet" && tokens[0] != "haiku") {
		return false
	}
	parseVersion := func(token string) int {
		// Eight-digit snapshot dates must never be treated as versions.
		if token == "" || len(token) >= 8 {
			return -1
		}
		for _, digit := range token {
			if digit < '0' || digit > '9' {
				return -1
			}
		}
		version, errAtoi := strconv.Atoi(token)
		if errAtoi != nil {
			return -1
		}
		return version
	}
	major := parseVersion(tokens[1])
	if tokens[0] == "haiku" {
		// Only the verified 5.5 family rejects prefill; do not infer future capabilities.
		return major == 5 && len(tokens) > 2 && parseVersion(tokens[2]) == 5
	}
	if major >= 5 {
		return true
	}
	return tokens[0] == "sonnet" && major == 4 && len(tokens) > 2 && parseVersion(tokens[2]) >= 6
}

// responsesSystemUnsupportedBlock represents a system-level content part that
// Claude cannot carry. Anthropic accepts text only in the top-level system field
// ("system.<i>.type: Input should be 'text'") and text, tool_addition and
// tool_removal in a role=system message, so images, files and unknown part types
// have no lossless mapping. The part is preserved as a typed marker instead of
// being dropped: silently discarding operator instructions is worse than a
// rejected request, and the marker lets the Claude executor fail the request with
// the offending type named. The original payload is not copied because the
// request can never succeed.
func responsesSystemUnsupportedBlock(part gjson.Result) []byte {
	partType := strings.TrimSpace(part.Get("type").String())
	if partType == "" {
		return nil
	}
	block := []byte(`{"type":""}`)
	block, _ = sjson.SetBytes(block, "type", partType)
	return block
}

// convertResponsesReasoningToClaudeThinking rebuilds one Claude thinking block
// from a Responses reasoning item so a replayed conversation keeps its chain of
// thought. Anthropic requires a signature on every thinking block and rejects an
// absent or empty one, so an item whose encrypted_content is missing or belongs
// to another provider is dropped rather than replayed as an unsigned block.
// Compatibility mode explicitly keeps the original opaque value as the
// signature for upstreams that use a provider-specific signature format.
// Anthropic does not verify the text against the signature, which is what makes
// the summarized text safe to restore alongside it.
func convertResponsesReasoningToClaudeThinking(item gjson.Result, preserveEmptyThinkingBlocks ...bool) []byte {
	encrypted := item.Get("encrypted_content").String()
	preserveEmpty := len(preserveEmptyThinkingBlocks) > 0 && preserveEmptyThinkingBlocks[0]
	if data, isRedacted := responsesRedactedThinkingData(encrypted); isRedacted {
		if data == "" {
			return nil
		}
		redactedPart := []byte(`{"type":"redacted_thinking","data":""}`)
		redactedPart, _ = sjson.SetBytes(redactedPart, "data", data)
		return redactedPart
	}

	signature, ok := sigcompat.CompatibleSignatureForProvider(sigcompat.SignatureProviderClaude, encrypted)
	if !ok {
		if !preserveEmpty {
			return nil
		}
		signature = encrypted
	}

	thinkingText := responsesReasoningText(item)
	thinkingPart := []byte(`{"type":"thinking","thinking":"","signature":""}`)
	thinkingPart, _ = sjson.SetBytes(thinkingPart, "thinking", thinkingText)
	thinkingPart, _ = sjson.SetBytes(thinkingPart, "signature", signature)
	return thinkingPart
}

// responsesRedactedThinkingData reports whether encrypted_content carries an
// Anthropic redacted_thinking payload and returns that payload.
func responsesRedactedThinkingData(encryptedContent string) (string, bool) {
	trimmed := strings.TrimSpace(encryptedContent)
	if !strings.HasPrefix(trimmed, ClaudeResponsesRedactedThinkingPrefix) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, ClaudeResponsesRedactedThinkingPrefix)), true
}

// responsesReasoningText collects the reasoning text of a Responses item. OpenAI
// splits it across summary[] parts of type summary_text and content[] parts of
// type reasoning_text. Claude only ever produces summaries, but callers echo the
// item back through whichever array their SDK models, so both are read. content[]
// is only consulted when summary[] carried nothing, otherwise a client that
// mirrors the text into both arrays would replay it twice.
func responsesReasoningText(item gjson.Result) string {
	if text := responsesReasoningPartsText(item.Get("summary")); text != "" {
		return text
	}
	return responsesReasoningPartsText(item.Get("content"))
}

func responsesReasoningPartsText(parts gjson.Result) string {
	if !parts.Exists() || !parts.IsArray() {
		return ""
	}
	var builder strings.Builder
	parts.ForEach(func(_, part gjson.Result) bool {
		if text := part.Get("text"); text.Exists() {
			builder.WriteString(text.String())
		} else if part.Type == gjson.String {
			builder.WriteString(part.String())
		}
		return true
	})
	return builder.String()
}

// claudeThinkingSeparatorForToolUse returns the most recent thinking block when
// the buffered assistant content ends with a server tool result, so the
// tool-use run that follows keeps a thinking block of its own. Upstreams that
// enforce Anthropic's thinking replay rules reject a tool_use glued directly
// onto a web_search_tool_result, while native Claude output always carries a
// fresh thinking block before the continued segment.
func claudeThinkingSeparatorForToolUse(parts [][]byte) []byte {
	if len(parts) == 0 {
		return nil
	}
	if gjson.GetBytes(parts[len(parts)-1], "type").String() != "web_search_tool_result" {
		return nil
	}
	for index := len(parts) - 1; index >= 0; index-- {
		if gjson.GetBytes(parts[index], "type").String() == "thinking" {
			return parts[index]
		}
	}
	return nil
}

func responsesToolResultCacheControl(source gjson.Result) gjson.Result {
	cacheControl := source.Get("cache_control")
	if cacheControl.IsObject() && cacheControl.Get("type").String() == "ephemeral" {
		return cacheControl
	}
	return gjson.Result{}
}

func applyResponsesToolResultContent(toolResult []byte, output gjson.Result) ([]byte, gjson.Result) {
	var cacheControl gjson.Result
	if output.Exists() && output.IsArray() {
		var partsJSON [][]byte
		hasImage := false
		hasFile := false
		droppedEmptyPart := false
		output.ForEach(func(_, part gjson.Result) bool {
			if partJSON := convertResponsesContentPartToClaude(part); len(partJSON) > 0 {
				if marker := responsesToolResultCacheControl(part); marker.Exists() {
					cacheControl = marker
				}
				if !contentPartHasVisibleContent(partJSON) {
					droppedEmptyPart = true
					return true
				}
				partsJSON = append(partsJSON, partJSON)
				partType := gjson.ParseBytes(partJSON).Get("type").String()
				if partType == "image" {
					hasImage = true
				}
				if partType == "document" {
					hasFile = true
				}
			}
			return true
		})
		if len(partsJSON) == 0 {
			if droppedEmptyPart {
				toolResult, _ = sjson.SetBytes(toolResult, "content", "")
				return toolResult, cacheControl
			}
			toolResult, _ = sjson.SetBytes(toolResult, "content", output.Raw)
			return toolResult, cacheControl
		}
		if len(partsJSON) == 1 && !hasImage && !hasFile {
			textPart := gjson.ParseBytes(partsJSON[0])
			if textPart.Get("type").String() == "text" {
				toolResult, _ = sjson.SetBytes(toolResult, "content", textPart.Get("text").String())
				return toolResult, cacheControl
			}
		}
		toolResult, _ = sjson.DeleteBytes(toolResult, "content")
		toolResult, _ = sjson.SetRawBytes(toolResult, "content", common.JoinRawArray(partsJSON))
		return toolResult, cacheControl
	}
	toolResult, _ = sjson.SetBytes(toolResult, "content", output.String())
	return toolResult, cacheControl
}

func convertResponsesContentPartToClaude(part gjson.Result) []byte {
	ptype := part.Get("type").String()
	switch ptype {
	case "input_text", "output_text":
		if t := part.Get("text"); t.Exists() {
			contentPart := []byte(`{"type":"text","text":""}`)
			contentPart, _ = sjson.SetBytes(contentPart, "text", t.String())
			return contentPart
		}
	case "input_image":
		url := part.Get("image_url").String()
		if url == "" {
			url = part.Get("url").String()
		}
		if url == "" {
			return nil
		}
		if strings.HasPrefix(url, "data:") {
			trimmed := strings.TrimPrefix(url, "data:")
			mediaAndData := strings.SplitN(trimmed, ";base64,", 2)
			mediaType := "application/octet-stream"
			data := ""
			if len(mediaAndData) == 2 {
				if mediaAndData[0] != "" {
					mediaType = mediaAndData[0]
				}
				data = mediaAndData[1]
			}
			if data == "" {
				return nil
			}
			contentPart := []byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`)
			contentPart, _ = sjson.SetBytes(contentPart, "source.media_type", mediaType)
			contentPart, _ = sjson.SetBytes(contentPart, "source.data", data)
			return contentPart
		}
		contentPart := []byte(`{"type":"image","source":{"type":"url","url":""}}`)
		contentPart, _ = sjson.SetBytes(contentPart, "source.url", url)
		return contentPart
	case "input_file":
		fileData := part.Get("file_data").String()
		if fileData == "" {
			return nil
		}
		mediaType := "application/octet-stream"
		data := fileData
		if strings.HasPrefix(fileData, "data:") {
			trimmed := strings.TrimPrefix(fileData, "data:")
			mediaAndData := strings.SplitN(trimmed, ";base64,", 2)
			if len(mediaAndData) == 2 {
				if mediaAndData[0] != "" {
					mediaType = mediaAndData[0]
				}
				data = mediaAndData[1]
			}
		}
		if mediaType == "application/octet-stream" && len(data) >= 8 {
			// Decode only the first two base64 groups to identify a PDF header.
			var prefix [6]byte
			if n, err := base64.StdEncoding.Decode(prefix[:], []byte(data[:8])); err == nil && strings.HasPrefix(string(prefix[:n]), "%PDF-") {
				mediaType = "application/pdf"
			}
		}
		contentPart := []byte(`{"type":"document","source":{"type":"base64","media_type":"","data":""}}`)
		contentPart, _ = sjson.SetBytes(contentPart, "source.media_type", mediaType)
		contentPart, _ = sjson.SetBytes(contentPart, "source.data", data)
		return contentPart
	}
	return nil
}

func isOpenAIResponsesApplyPatchCustomTool(toolType string, tool gjson.Result) bool {
	return toolType == "custom" && strings.TrimSpace(tool.Get("name").String()) == "apply_patch"
}

func convertResponsesToolDescriptorToClaude(descriptor responsesToolDescriptor, claudeName string) ([]byte, bool) {
	overrideName := claudeName
	if overrideName == "" && !descriptor.direct {
		overrideName = descriptor.name
	}
	switch descriptor.toolType {
	case "function":
		return convertResponsesFunctionToolToClaude(descriptor.tool, overrideName)
	case "custom":
		return convertResponsesCustomToolToClaude(descriptor.tool, overrideName)
	case "web_search":
		return convertResponsesWebSearchToolToClaude(descriptor.tool)
	default:
		if isUnsupportedOpenAIBuiltinToolType(descriptor.toolType) {
			return nil, false
		}
		if descriptor.tool.Get("name").String() == "" {
			return nil, false
		}
		return []byte(descriptor.tool.Raw), true
	}
}

type responsesToolSource struct {
	tools    gjson.Result
	priority int // Top-level tools use 0; all additional_tools sources use 1.
}

func responsesToolSources(root gjson.Result) []responsesToolSource {
	var sources []responsesToolSource
	appendSource := func(tools gjson.Result, priority int) {
		if tools.Exists() && tools.IsArray() {
			sources = append(sources, responsesToolSource{tools: tools, priority: priority})
		}
	}

	appendSource(root.Get("tools"), 0)
	if input := root.Get("input"); input.Exists() && input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").String() == "additional_tools" {
				appendSource(item.Get("tools"), 1)
			}
			return true
		})
	}
	return sources
}

type responsesToolDescriptor struct {
	name           string
	childName      string
	namespace      string
	toolType       string
	tool           gjson.Result
	sourcePriority int
	direct         bool
	order          int
}

func responsesToolDescriptors(root gjson.Result) []responsesToolDescriptor {
	var descriptors []responsesToolDescriptor
	appendDescriptor := func(tool gjson.Result, name, childName, namespaceName, toolType string, sourcePriority int, direct bool) {
		if name == "" {
			return
		}
		descriptors = append(descriptors, responsesToolDescriptor{
			name:           name,
			childName:      childName,
			namespace:      namespaceName,
			toolType:       toolType,
			tool:           tool,
			sourcePriority: sourcePriority,
			direct:         direct,
			order:          len(descriptors),
		})
	}
	appendNamespaceChildren := func(namespaceTool gjson.Result, sourcePriority int) {
		namespaceName := strings.TrimSpace(namespaceTool.Get("name").String())
		children := namespaceTool.Get("tools")
		if !children.Exists() || !children.IsArray() {
			return
		}
		children.ForEach(func(_, child gjson.Result) bool {
			childName := responsesToolName(child)
			if childName == "" {
				return true
			}
			qualifiedName := qualifyResponsesNamespaceToolName(namespaceName, childName)
			switch strings.TrimSpace(child.Get("type").String()) {
			case "", "function":
				appendDescriptor(child, qualifiedName, childName, namespaceName, "function", sourcePriority, false)
			case "custom":
				if !isOpenAIResponsesApplyPatchCustomTool("custom", child) {
					appendDescriptor(child, qualifiedName, childName, namespaceName, "custom", sourcePriority, false)
				}
			}
			return true
		})
	}
	for _, source := range responsesToolSources(root) {
		source.tools.ForEach(func(_, tool gjson.Result) bool {
			toolType := strings.TrimSpace(tool.Get("type").String())
			switch toolType {
			case "", "function":
				appendDescriptor(tool, responsesToolName(tool), "", "", "function", source.priority, true)
			case "custom":
				if !isOpenAIResponsesApplyPatchCustomTool("custom", tool) {
					appendDescriptor(tool, responsesToolName(tool), "", "", "custom", source.priority, true)
				}
			case "namespace":
				appendNamespaceChildren(tool, source.priority)
			case "web_search":
				if externalWebAccess := tool.Get("external_web_access"); externalWebAccess.Exists() && !externalWebAccess.Bool() {
					return true
				}
				name := strings.TrimSpace(tool.Get("name").String())
				if name == "" {
					name = "web_search"
				}
				appendDescriptor(tool, name, "", "", "web_search", source.priority, true)
			default:
				if isUnsupportedOpenAIBuiltinToolType(toolType) {
					return true
				}
				appendDescriptor(tool, strings.TrimSpace(tool.Get("name").String()), "", "", toolType, source.priority, true)
			}
			return true
		})
	}
	return descriptors
}

func responsesToolDescriptorPrecedes(left, right responsesToolDescriptor) bool {
	// Keep top-level tools ahead of additional_tools, then let direct
	// declarations win over namespace children within the same source class.
	if left.sourcePriority != right.sourcePriority {
		return left.sourcePriority < right.sourcePriority
	}
	if left.direct != right.direct {
		return left.direct
	}
	return left.order < right.order
}

func responsesToolWinners(root gjson.Result) map[string]responsesToolDescriptor {
	winners := map[string]responsesToolDescriptor{}
	for _, descriptor := range responsesToolDescriptors(root) {
		current, exists := winners[descriptor.name]
		if !exists || responsesToolDescriptorPrecedes(descriptor, current) {
			winners[descriptor.name] = descriptor
		}
	}
	return winners
}

func responsesToolNameMap(root gjson.Result, acceptedToolNames map[string]struct{}) map[string]string {
	toolNameMap := map[string]string{}
	descriptors := responsesToolDescriptors(root)
	winners := responsesToolWinners(root)

	// Direct tool names are canonical aliases and must win over namespace
	// child aliases, regardless of declaration order.
	for _, descriptor := range descriptors {
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order || !descriptor.direct {
			continue
		}
		if _, accepted := acceptedToolNames[descriptor.name]; !accepted {
			continue
		}
		toolNameMap[descriptor.name] = descriptor.name
	}

	// Namespace aliases fill only names that are not already owned by a
	// winning direct function/custom tool.
	for _, descriptor := range descriptors {
		winner, ok := winners[descriptor.name]
		if !ok || winner.order != descriptor.order || descriptor.direct || descriptor.childName == "" {
			continue
		}
		if _, accepted := acceptedToolNames[descriptor.name]; !accepted {
			continue
		}
		if _, exists := toolNameMap[descriptor.childName]; exists {
			continue
		}
		toolNameMap[descriptor.childName] = descriptor.name
	}
	return toolNameMap
}

func responsesCustomToolNames(requestRawJSON []byte) map[string]struct{} {
	names := make(map[string]struct{})
	root := gjson.ParseBytes(requestRawJSON)
	winners := responsesToolWinners(root)
	toolNames := buildClaudeToolNamesWithWinners(root, winners)
	for name, descriptor := range winners {
		if descriptor.toolType == "custom" {
			names[name] = struct{}{}
			if cName := toolNames.claudeName(name); cName != "" {
				names[cName] = struct{}{}
			}
		}
	}
	return names
}

func unwrapCustomToolInput(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if v := gjson.Get(trimmed, "input"); v.Exists() {
		if v.Type == gjson.String {
			return v.String()
		}
		return v.Raw
	}
	idx := strings.Index(trimmed, `"input"`)
	if idx >= 0 {
		rest := strings.TrimSpace(trimmed[idx+7:])
		if strings.HasPrefix(rest, ":") {
			rest = strings.TrimSpace(rest[1:])
			if strings.HasPrefix(rest, `"`) {
				content := rest[1:]
				var unescaped strings.Builder
				inEscape := false
				for i := 0; i < len(content); i++ {
					c := content[i]
					if inEscape {
						switch c {
						case '"', '\\', '/':
							unescaped.WriteByte(c)
						case 'b':
							unescaped.WriteByte('\b')
						case 'f':
							unescaped.WriteByte('\f')
						case 'n':
							unescaped.WriteByte('\n')
						case 'r':
							unescaped.WriteByte('\r')
						case 't':
							unescaped.WriteByte('\t')
						case 'u':
							if i+4 < len(content) {
								if r, err := strconv.ParseUint(content[i+1:i+5], 16, 16); err == nil {
									if utf16.IsSurrogate(rune(r)) && i+10 < len(content) && content[i+5:i+7] == `\u` {
										if r2, err2 := strconv.ParseUint(content[i+7:i+11], 16, 16); err2 == nil {
											unescaped.WriteRune(utf16.DecodeRune(rune(r), rune(r2)))
											i += 10
											inEscape = false
											continue
										}
									}
									unescaped.WriteRune(rune(r))
									i += 4
									inEscape = false
									continue
								}
							}
							unescaped.WriteByte('\\')
							unescaped.WriteByte('u')
						default:
							unescaped.WriteByte('\\')
							unescaped.WriteByte(c)
						}
						inEscape = false
					} else if c == '\\' {
						inEscape = true
					} else if c == '"' {
						break
					} else {
						unescaped.WriteByte(c)
					}
				}
				if inEscape {
					unescaped.WriteByte('\\')
				}
				return unescaped.String()
			}
		}
	}
	return arguments
}

func convertResponsesFunctionToolToClaude(tool gjson.Result, overrideName string) ([]byte, bool) {
	name := strings.TrimSpace(overrideName)
	if name == "" {
		name = sanitizeClaudeFunctionName(responsesToolName(tool))
	}
	if name == "" {
		return nil, false
	}

	tJSON := []byte(`{"name":"","description":"","input_schema":{}}`)
	tJSON, _ = sjson.SetBytes(tJSON, "name", name)
	if d := responsesToolDescription(tool); d != "" {
		tJSON, _ = sjson.SetBytes(tJSON, "description", d)
	}
	tJSON, _ = sjson.SetRawBytes(tJSON, "input_schema", util.NormalizeClaudeToolInputSchema([]byte(responsesToolParameters(tool).Raw)))
	tJSON = common.AttachCacheControl(tJSON, tool)
	if !gjson.GetBytes(tJSON, "cache_control").Exists() {
		tJSON = common.AttachCacheControl(tJSON, tool.Get("function"))
	}
	return tJSON, true
}

func convertResponsesCustomToolToClaude(tool gjson.Result, overrideName string) ([]byte, bool) {
	name := strings.TrimSpace(overrideName)
	if name == "" {
		name = sanitizeClaudeFunctionName(responsesToolName(tool))
	}
	if name == "" {
		return nil, false
	}

	tJSON := []byte(`{"name":"","description":"","input_schema":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}}`)
	tJSON, _ = sjson.SetBytes(tJSON, "name", name)
	if description := responsesToolDescription(tool); description != "" {
		tJSON, _ = sjson.SetBytes(tJSON, "description", description)
	}
	tJSON = common.AttachCacheControl(tJSON, tool)
	return tJSON, true
}

func convertResponsesWebSearchToolToClaude(tool gjson.Result) ([]byte, bool) {
	if externalWebAccess := tool.Get("external_web_access"); externalWebAccess.Exists() && !externalWebAccess.Bool() {
		return nil, false
	}

	name := strings.TrimSpace(tool.Get("name").String())
	if name == "" {
		name = "web_search"
	}
	tJSON := []byte(`{"type":"web_search_20250305","name":""}`)
	tJSON, _ = sjson.SetBytes(tJSON, "name", name)
	if maxUses := tool.Get("max_uses"); maxUses.Exists() {
		tJSON, _ = sjson.SetBytes(tJSON, "max_uses", maxUses.Int())
	}
	if allowedDomains := tool.Get("filters.allowed_domains"); allowedDomains.Exists() && allowedDomains.IsArray() {
		tJSON, _ = sjson.SetRawBytes(tJSON, "allowed_domains", []byte(allowedDomains.Raw))
	}
	if userLocation := tool.Get("user_location"); userLocation.Exists() && userLocation.IsObject() {
		tJSON, _ = sjson.SetRawBytes(tJSON, "user_location", []byte(userLocation.Raw))
	}
	return tJSON, true
}

func responsesToolName(tool gjson.Result) string {
	if name := strings.TrimSpace(tool.Get("name").String()); name != "" {
		return name
	}
	return strings.TrimSpace(tool.Get("function.name").String())
}

func responsesToolDescription(tool gjson.Result) string {
	if description := tool.Get("description").String(); description != "" {
		return description
	}
	return tool.Get("function.description").String()
}

func responsesToolParameters(tool gjson.Result) gjson.Result {
	for _, path := range []string{
		"parameters",
		"parametersJsonSchema",
		"input_schema",
		"function.parameters",
		"function.parametersJsonSchema",
	} {
		if parameters := tool.Get(path); parameters.Exists() {
			return parameters
		}
	}
	return gjson.Result{}
}

func qualifyResponsesNamespaceToolName(namespaceName, childName string) string {
	childName = strings.TrimSpace(childName)
	if childName == "" || namespaceName == "" || strings.HasPrefix(childName, "mcp__") {
		return childName
	}
	if childName == namespaceName || strings.HasPrefix(childName, namespaceName+"__") {
		return childName
	}
	if strings.HasSuffix(namespaceName, "__") {
		return namespaceName + childName
	}
	return namespaceName + "__" + childName
}

func splitResponsesQualifiedFunctionCallFromRequest(requestRawJSON []byte, qualifiedName string) (name, namespace string) {
	qualifiedName = strings.TrimSpace(qualifiedName)
	if qualifiedName == "" {
		return "", ""
	}

	root := gjson.ParseBytes(requestRawJSON)
	winners := responsesToolWinners(root)
	toolNames := buildClaudeToolNamesWithWinners(root, winners)
	identity := toolNames.responseIdentity(qualifiedName)

	descriptor, ok := winners[identity]
	if !ok {
		return identity, ""
	}
	if !descriptor.direct {
		return descriptor.childName, descriptor.namespace
	}
	return identity, ""
}

func isUnsupportedOpenAIBuiltinToolType(toolType string) bool {
	switch toolType {
	case "image_generation", "file_search", "code_interpreter", "computer_use_preview":
		return true
	default:
		return false
	}
}

// normalizeCodexAgentMessages rewrites Codex multi-agent v2 "agent_message"
// input items into plain user "message" items so the Claude translator does
// not drop the delegated task text. Encrypted content parts are surfaced as
// input_text, mirroring the multi-agent v2 optimizer used for other upstreams.
func normalizeCodexAgentMessages(payload []byte) []byte {
	input := gjson.GetBytes(payload, "input")
	if !input.IsArray() {
		return payload
	}
	updated := payload
	changed := false
	for itemIndex, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "agent_message" {
			continue
		}
		itemPath := "input." + strconv.Itoa(itemIndex)
		var errSet error
		if content := item.Get("content"); content.IsArray() {
			for partIndex, part := range content.Array() {
				if strings.TrimSpace(part.Get("type").String()) != "encrypted_content" {
					continue
				}
				enc := part.Get("encrypted_content")
				if enc.Type != gjson.String {
					continue
				}
				partPath := itemPath + ".content." + strconv.Itoa(partIndex)
				if updated, errSet = sjson.SetBytes(updated, partPath+".type", "input_text"); errSet != nil {
					return payload
				}
				if updated, errSet = sjson.SetBytes(updated, partPath+".text", enc.String()); errSet != nil {
					return payload
				}
				var errDelete error
				if updated, errDelete = sjson.DeleteBytes(updated, partPath+".encrypted_content"); errDelete != nil {
					return payload
				}
			}
		}
		if updated, errSet = sjson.SetBytes(updated, itemPath+".role", "user"); errSet != nil {
			return payload
		}
		if updated, errSet = sjson.SetBytes(updated, itemPath+".type", "message"); errSet != nil {
			return payload
		}
		changed = true
	}
	if !changed {
		return payload
	}
	return updated
}

// ConvertOpenAIResponsesRequestToClaudeChecked preserves the legacy conversion and reports emptied user turns.
func ConvertOpenAIResponsesRequestToClaudeChecked(modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	var drops common.UserTurnDrops
	body := convertOpenAIResponsesRequestToClaude(modelName, rawJSON, stream, false, &drops)
	return body, drops.Err()
}

// ConvertOpenAIResponsesRequestToClaudeWithCompatChecked preserves the legacy conversion and reports emptied user turns.
func ConvertOpenAIResponsesRequestToClaudeWithCompatChecked(modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	var drops common.UserTurnDrops
	body := convertOpenAIResponsesRequestToClaude(modelName, rawJSON, stream, true, &drops)
	return body, drops.Err()
}

// defaultClaudeResponsesOutputLimit uses registered model capacity for an omitted
// output limit. Fable retains this fork's conservative 32k default; explicit
// caller limits continue through the existing payload and thinking pipeline.
func defaultClaudeResponsesOutputLimit(modelName string) int {
	const fallback = 32000
	info := registry.LookupModelInfo(modelName, "claude")
	if info == nil || info.MaxCompletionTokens <= 0 {
		return fallback
	}
	if strings.Contains(strings.ToLower(modelName), "fable") && info.MaxCompletionTokens > fallback {
		return fallback
	}
	return info.MaxCompletionTokens
}
