// Package openai provides request translation functionality for OpenAI to Claude Code API compatibility.
// It handles parsing and transforming OpenAI Chat Completions API requests into Claude Code API format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between OpenAI API format and Claude Code API's expected format.
package chat_completions

import (
	"context"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ConvertOpenAIRequestToClaude parses and transforms an OpenAI Chat Completions API request into Claude Code API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Claude Code API.
// The function performs comprehensive transformation including:
// 1. Model name mapping and parameter extraction (max_tokens, top_p, etc.)
// 2. Message content conversion from OpenAI to Claude Code format
// 3. Tool call and tool result handling with proper ID mapping
// 4. Image data conversion from OpenAI data URLs to Claude Code base64 format
// 5. Stop sequence and streaming configuration handling
//
// Parameters:
//   - modelName: The name of the model to use for the request
//   - rawJSON: The raw JSON request data from the OpenAI API
//   - stream: A boolean indicating if the request is for a streaming response
//
// Returns:
//   - []byte: The transformed request data in Claude Code API format
func ConvertOpenAIRequestToClaude(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertOpenAIRequestToClaude(context.Background(), modelName, inputRawJSON, stream, false, nil)
}

// ConvertOpenAIRequestToClaudeWithCompat preserves assistant reasoning content
// as an unsigned thinking block for configured compatibility endpoints.
func ConvertOpenAIRequestToClaudeWithCompat(modelName string, inputRawJSON []byte, stream bool) []byte {
	return convertOpenAIRequestToClaude(context.Background(), modelName, inputRawJSON, stream, true, nil)
}

type chatSystemPlacementKey struct{}

// WithChatSystemPlacement pins the executor's wire decision for this request.
func WithChatSystemPlacement(ctx context.Context, inPlace bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, chatSystemPlacementKey{}, inPlace)
}

// ChatSystemTurnsEnabled reports whether the executor selected in-place
// placement for this Chat request. Other source formats have no pin.
func ChatSystemTurnsEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	inPlace, _ := ctx.Value(chatSystemPlacementKey{}).(bool)
	return inPlace
}

// SupportsChatSystemTurns limits the new placement to known Claude models.
// Unknown gateway aliases retain the existing top-level conversion.
func SupportsChatSystemTurns(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	model = model[strings.LastIndexByte(model, '/')+1:]
	switch model {
	case "claude-opus-4-8", "claude-opus-5", "claude-opus-5-5", "claude-sonnet-5", "claude-sonnet-5-5",
		"claude-haiku-5-5", "claude-fable-5", "claude-fable-5-1", "claude-fable-5-2":
		return true
	}
	return false
}

func convertOpenAIRequestToClaude(ctx context.Context, modelName string, inputRawJSON []byte, stream, preserveEmptyThinkingBlocks bool, drops *common.UserTurnDrops) []byte {
	rawJSON := inputRawJSON

	userID := common.DeriveClaudeUserID(rawJSON)

	// Base Claude Code API template with default max_tokens value
	out := []byte(`{"model":"","max_tokens":32000,"messages":[],"metadata":{}}`)
	out, _ = sjson.SetBytes(out, "metadata.user_id", userID)

	root := gjson.ParseBytes(rawJSON)

	// Convert OpenAI reasoning_effort to Claude thinking config.
	if v := root.Get("reasoning_effort"); v.Exists() {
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

	// Model mapping to specify which Claude Code model to use
	out, _ = sjson.SetBytes(out, "model", modelName)

	// Max tokens configuration with fallback to default value.
	// OpenAI Chat Completions deprecated max_tokens in favor of
	// max_completion_tokens, so accept either spelling.
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		if maxTokens := root.Get(field); maxTokens.Type == gjson.Number {
			out, _ = sjson.SetBytes(out, "max_tokens", maxTokens.Int())
			break
		}
	}

	// Top P setting for nucleus sampling.
	if topP := root.Get("top_p"); topP.Type == gjson.Number {
		out, _ = sjson.SetBytes(out, "top_p", topP.Float())
	}

	// Stop sequences configuration for custom termination conditions
	if stop := root.Get("stop"); stop.IsArray() || stop.Type == gjson.String {
		if stop.IsArray() {
			var stopSequences []string
			stop.ForEach(func(_, value gjson.Result) bool {
				if value.Type == gjson.String && value.String() != "" {
					stopSequences = append(stopSequences, value.String())
				}
				return true
			})
			if len(stopSequences) > 0 {
				out, _ = sjson.SetBytes(out, "stop_sequences", stopSequences)
			}
		} else if stop.String() != "" {
			out, _ = sjson.SetBytes(out, "stop_sequences", []string{stop.String()})
		}
	}

	// Stream configuration to enable or disable streaming responses
	out, _ = sjson.SetBytes(out, "stream", stream)

	formatInstruction := ""
	if schema, ok := common.ClaudeOutputFormatSchema(modelName, root.Get("response_format")); ok {
		out, _ = sjson.SetBytes(out, "output_config.format.type", "json_schema")
		out, _ = sjson.SetRawBytes(out, "output_config.format.schema", []byte(schema.Raw))
		formatInstruction = common.BuildClaudeOutputFormatDescription(root.Get("response_format"))
	}

	// Process messages and transform them to Claude Code format
	if messages := root.Get("messages"); messages.Exists() && messages.IsArray() {
		lastToolMessage := map[string]gjson.Result{}
		messages.ForEach(func(_, message gjson.Result) bool {
			if message.Get("role").String() == "tool" {
				rawID := message.Get("tool_call_id").String()
				if rawID != "" {
					lastToolMessage[rawID] = message
				}
			}
			return true
		})
		emittedToolResults := map[string]struct{}{}

		inPlace, pinned := ctx.Value(chatSystemPlacementKey{}).(bool)
		if !pinned {
			inPlace = SupportsChatSystemTurns(modelName)
		}
		conversationStarted := false
		systemBlocks := make([][]byte, 0)
		messageAccumulator := common.NewClaudeMessageAccumulator(int(root.Get("messages.#").Int()))
		messages.ForEach(func(_, message gjson.Result) bool {
			role := message.Get("role").String()
			contentResult := message.Get("content")

			switch role {
			// Leading instructions stay in system. Later instructions keep
			// their own turn when the selected Claude wire supports it.
			case "system", "developer":
				systemStart := len(systemBlocks)
				if contentResult.Exists() && contentResult.Type == gjson.String && strings.TrimSpace(contentResult.String()) != "" {
					textPart := []byte(`{"type":"text","text":""}`)
					textPart, _ = sjson.SetBytes(textPart, "text", contentResult.String())
					textPart = common.AttachCacheControl(textPart, message)
					systemBlocks = append(systemBlocks, textPart)
				} else if contentResult.Exists() && contentResult.IsArray() {
					contentResult.ForEach(func(_, part gjson.Result) bool {
						if part.Get("type").String() == "text" {
							txt := part.Get("text").String()
							if strings.TrimSpace(txt) == "" {
								if part.Get("cache_control").Exists() && len(systemBlocks) > systemStart {
									prevIdx := len(systemBlocks) - 1
									if !gjson.GetBytes(systemBlocks[prevIdx], "cache_control").Exists() {
										systemBlocks[prevIdx] = common.AttachCacheControl(systemBlocks[prevIdx], part)
									}
								}
								return true
							}
							textPart := []byte(`{"type":"text","text":""}`)
							textPart, _ = sjson.SetBytes(textPart, "text", txt)
							textPart = common.AttachCacheControl(textPart, part)
							systemBlocks = append(systemBlocks, textPart)
						}
						return true
					})
					// Message-level cache_control applies to the last system block from this message.
					if message.Get("cache_control").Exists() && len(systemBlocks) > systemStart {
						lastIdx := len(systemBlocks) - 1
						if !gjson.GetBytes(systemBlocks[lastIdx], "cache_control").Exists() {
							systemBlocks[lastIdx] = common.AttachCacheControl(systemBlocks[lastIdx], message)
						}
					}
				}
				if inPlace && conversationStarted && len(systemBlocks) > systemStart {
					messageAccumulator.QueueSystemTurn(systemBlocks[systemStart:])
					systemBlocks = systemBlocks[:systemStart]
				}
			case "user", "assistant":
				conversationStarted = true
				contentBlocks := make([][]byte, 0, 4)
				if preserveEmptyThinkingBlocks && role == "assistant" {
					if reasoningContent := message.Get("reasoning_content"); reasoningContent.Type == gjson.String && strings.TrimSpace(reasoningContent.String()) != "" {
						part := []byte(`{"type":"thinking","thinking":"","signature":""}`)
						part, _ = sjson.SetBytes(part, "thinking", reasoningContent.String())
						contentBlocks = append(contentBlocks, part)
					}
				}

				// Handle content based on its type
				if contentResult.Exists() && contentResult.Type == gjson.String && strings.TrimSpace(contentResult.String()) != "" {
					part := []byte(`{"type":"text","text":""}`)
					part, _ = sjson.SetBytes(part, "text", contentResult.String())
					contentBlocks = append(contentBlocks, part)
				} else if contentResult.Exists() && contentResult.IsArray() {
					contentResult.ForEach(func(_, part gjson.Result) bool {
						claudePart := convertOpenAIContentPartToClaudePart(part)
						if claudePart != "" {
							contentBlocks = append(contentBlocks, []byte(claudePart))
						} else if partType := part.Get("type").String(); partType == "text" {
							if part.Get("cache_control").Exists() && len(contentBlocks) > 0 {
								prevIdx := len(contentBlocks) - 1
								if !gjson.GetBytes(contentBlocks[prevIdx], "cache_control").Exists() {
									contentBlocks[prevIdx] = common.AttachCacheControl(contentBlocks[prevIdx], part)
								}
							}
						} else if role == "user" && common.IsAttachmentPart(part.Get("type").String()) {
							drops.Drop(part.Get("type").String())
						}
						return true
					})
				}

				if role == "user" {
					drops.EndTurn(common.CountSendableParts(contentBlocks))
				}

				// Handle tool calls (for assistant messages)
				if toolCalls := message.Get("tool_calls"); toolCalls.Exists() && toolCalls.IsArray() && role == "assistant" {
					toolCalls.ForEach(func(_, toolCall gjson.Result) bool {
						if toolCall.Get("type").String() == "function" {
							toolCallID := toolCall.Get("id").String()
							if toolCallID == "" {
								toolCallID = common.GenerateClaudeToolCallID()
							}
							toolCallID = util.SanitizeClaudeToolID(toolCallID)

							function := toolCall.Get("function")
							toolUse := []byte(`{"type":"tool_use","id":"","name":"","input":{}}`)
							toolUse, _ = sjson.SetBytes(toolUse, "id", toolCallID)
							toolUse, _ = sjson.SetBytes(toolUse, "name", function.Get("name").String())

							// Parse arguments for the tool call
							if args := function.Get("arguments"); args.Exists() {
								argsStr := args.String()
								if argsStr != "" && gjson.Valid(argsStr) {
									argsJSON := gjson.Parse(argsStr)
									if argsJSON.IsObject() {
										toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte(argsJSON.Raw))
									} else {
										toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte("{}"))
									}
								} else {
									toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte("{}"))
								}
							} else {
								toolUse, _ = sjson.SetRawBytes(toolUse, "input", []byte("{}"))
							}

							contentBlocks = append(contentBlocks, toolUse)
						}
						return true
					})
				}

				msg := []byte(`{"role":"","content":[]}`)
				msg, _ = sjson.SetBytes(msg, "role", role)
				msg, _ = sjson.SetRawBytes(msg, "content", common.JoinRawArray(contentBlocks))
				msg = common.AttachMessageCacheControl(msg, message)
				messageAccumulator.Append(msg)

			case "tool":
				conversationStarted = true
				// Handle tool result messages conversion
				rawID := message.Get("tool_call_id").String()
				toolCallID := util.SanitizeClaudeToolID(rawID)
				if rawID != "" {
					if _, exists := emittedToolResults[rawID]; exists {
						return true
					}
					emittedToolResults[rawID] = struct{}{}
				}

				targetMsg := message
				if rawID != "" {
					if lastMsg, exists := lastToolMessage[rawID]; exists {
						targetMsg = lastMsg
					}
				}
				toolContentResult := targetMsg.Get("content")

				msg := []byte(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"","content":""}]}`)
				msg, _ = sjson.SetBytes(msg, "content.0.tool_use_id", toolCallID)
				toolResultContent, toolResultContentRaw := convertOpenAIToolResultContent(toolContentResult)
				if toolResultContentRaw {
					msg, _ = sjson.SetRawBytes(msg, "content.0.content", []byte(toolResultContent))
				} else {
					msg, _ = sjson.SetBytes(msg, "content.0.content", toolResultContent)
				}
				// Claude accepts cache_control on the tool_result block, not its nested content.
				msg = common.AttachToolMessageCacheControl(msg, targetMsg)
				messageAccumulator.Append(msg)
			}
			return true
		})

		messageBlocks := messageAccumulator.Messages()
		systemBlocks = append(systemBlocks, messageAccumulator.UnemittedSystemBlocks()...)
		if formatInstruction != "" {
			block := []byte(`{"type":"text","text":""}`)
			block, _ = sjson.SetBytes(block, "text", formatInstruction)
			systemBlocks = append(systemBlocks, block)
		}

		// Preserve a minimal conversational turn for system-only inputs.
		// Claude payloads with top-level system instructions but no messages are risky for downstream validation.
		if len(messageBlocks) == 0 && len(systemBlocks) > 0 {
			messageBlocks = append(messageBlocks, []byte(`{"role":"user","content":[{"type":"text","text":""}]}`))
		}

		if len(systemBlocks) > 0 {
			out, _ = sjson.SetRawBytes(out, "system", common.JoinRawArray(systemBlocks))
		}
		if len(messageBlocks) > 0 {
			out = common.SetRawArrayItems(out, "messages", messageBlocks)
		}
	}

	// Tools mapping: OpenAI tools -> Claude Code tools
	allowedToolNames := make(map[string]struct{})
	isAllowedTools := false
	allowedMode := "auto"
	if toolChoice := root.Get("tool_choice"); toolChoice.Exists() && toolChoice.IsObject() && toolChoice.Get("type").String() == "allowed_tools" {
		isAllowedTools = true
		toolList := toolChoice.Get("allowed_tools.tools")
		if !toolList.Exists() {
			toolList = toolChoice.Get("tools")
		}
		for _, t := range toolList.Array() {
			fnName := strings.TrimSpace(t.Get("function.name").String())
			if fnName == "" {
				fnName = strings.TrimSpace(t.Get("name").String())
			}
			if fnName != "" {
				allowedToolNames[fnName] = struct{}{}
			}
		}
		modeVal := strings.ToLower(strings.TrimSpace(toolChoice.Get("allowed_tools.mode").String()))
		if modeVal == "" {
			modeVal = strings.ToLower(strings.TrimSpace(toolChoice.Get("mode").String()))
		}
		if modeVal != "" {
			allowedMode = modeVal
		}
	}

	var anthropicTools [][]byte
	if tools := root.Get("tools"); tools.Exists() && tools.IsArray() && len(tools.Array()) > 0 {
		tools.ForEach(func(_, tool gjson.Result) bool {
			if tool.Get("type").String() == "function" {
				function := tool.Get("function")
				fnName := function.Get("name").String()
				if isAllowedTools {
					if _, ok := allowedToolNames[fnName]; !ok {
						return true
					}
				}
				anthropicTool := []byte(`{"name":"","description":""}`)
				anthropicTool, _ = sjson.SetBytes(anthropicTool, "name", fnName)
				anthropicTool, _ = sjson.SetBytes(anthropicTool, "description", function.Get("description").String())

				// Convert parameters schema for the tool
				if parameters := function.Get("parameters"); parameters.Exists() {
					anthropicTool, _ = sjson.SetRawBytes(anthropicTool, "input_schema", util.NormalizeClaudeToolInputSchema([]byte(parameters.Raw)))
				} else if parameters := function.Get("parametersJsonSchema"); parameters.Exists() {
					anthropicTool, _ = sjson.SetRawBytes(anthropicTool, "input_schema", util.NormalizeClaudeToolInputSchema([]byte(parameters.Raw)))
				} else {
					anthropicTool, _ = sjson.SetRawBytes(anthropicTool, "input_schema", util.NormalizeClaudeToolInputSchema(nil))
				}
				anthropicTool = common.AttachCacheControl(anthropicTool, tool)
				if !gjson.GetBytes(anthropicTool, "cache_control").Exists() {
					anthropicTool = common.AttachCacheControl(anthropicTool, function)
				}
				strict := function.Get("strict")
				if !strict.Exists() {
					strict = tool.Get("strict")
				}
				if strict.Exists() {
					if strict.Type == gjson.True {
						anthropicTool, _ = sjson.SetBytes(anthropicTool, "strict", true)
					} else if strict.Type == gjson.False {
						anthropicTool, _ = sjson.SetBytes(anthropicTool, "strict", false)
					}
				}

				anthropicTools = append(anthropicTools, anthropicTool)
			}
			return true
		})

		if len(anthropicTools) > 0 {
			out, _ = sjson.SetRawBytes(out, "tools", common.JoinRawArray(anthropicTools))
		} else {
			out, _ = sjson.DeleteBytes(out, "tools")
		}
	}

	// Unknown selections must not fall back to implicit permission to use tools.
	// Tool choice mapping from OpenAI format to Claude Code format.
	if isAllowedTools {
		if len(anthropicTools) == 0 || (allowedMode != "auto" && allowedMode != "required") {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
		} else if allowedMode == "required" {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"any"}`))
		} else {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto"}`))
		}
	} else if toolChoice := root.Get("tool_choice"); toolChoice.Exists() && toolChoice.Type != gjson.Null {
		switch toolChoice.Type {
		case gjson.String:
			choice := toolChoice.String()
			switch choice {
			case "none":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
			case "auto":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto"}`))
			case "required":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"any"}`))
			default:
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
			}
		case gjson.JSON:
			choiceType := toolChoice.Get("type").String()
			switch choiceType {
			case "none":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
			case "auto":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto"}`))
			case "required", "any":
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"any"}`))
			case "function":
				functionName := toolChoice.Get("function.name").String()
				if functionName == "" {
					functionName = toolChoice.Get("name").String()
				}
				if functionName != "" {
					toolChoiceJSON := []byte(`{"type":"tool","name":""}`)
					toolChoiceJSON, _ = sjson.SetBytes(toolChoiceJSON, "name", functionName)
					out, _ = sjson.SetRawBytes(out, "tool_choice", toolChoiceJSON)
				} else {
					out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
				}
			default:
				out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
			}
		default:
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"none"}`))
		}
	}

	if parallelToolCalls := root.Get("parallel_tool_calls"); parallelToolCalls.Type == gjson.False {
		if gjson.GetBytes(out, "tool_choice").Exists() {
			if gjson.GetBytes(out, "tool_choice.type").String() != "none" {
				out, _ = sjson.SetBytes(out, "tool_choice.disable_parallel_tool_use", true)
			}
		} else if gjson.GetBytes(out, "tools").Exists() {
			out, _ = sjson.SetRawBytes(out, "tool_choice", []byte(`{"type":"auto","disable_parallel_tool_use":true}`))
		}
	}

	return out
}

func convertOpenAIContentPartToClaudePartRaw(part gjson.Result) []byte {
	switch part.Get("type").String() {
	case "text":
		txt := part.Get("text").String()
		if strings.TrimSpace(txt) == "" {
			return nil
		}
		textPart := []byte(`{"type":"text","text":""}`)
		textPart, _ = sjson.SetBytes(textPart, "text", txt)
		return textPart

	case "image_url":
		return []byte(convertOpenAIImageURLToClaudePart(part.Get("image_url.url").String()))

	case "file":
		fileData := part.Get("file.file_data").String()
		if strings.HasPrefix(fileData, "data:") {
			semicolonIdx := strings.Index(fileData, ";")
			commaIdx := strings.Index(fileData, ",")
			if semicolonIdx != -1 && commaIdx != -1 && commaIdx > semicolonIdx {
				mediaType := strings.TrimPrefix(fileData[:semicolonIdx], "data:")
				data := fileData[commaIdx+1:]
				docPart := []byte(`{"type":"document","source":{"type":"base64","media_type":"","data":""}}`)
				docPart, _ = sjson.SetBytes(docPart, "source.media_type", mediaType)
				docPart, _ = sjson.SetBytes(docPart, "source.data", data)
				return docPart
			}
		}
	}

	return nil
}

func convertOpenAIContentPartToClaudePart(part gjson.Result) string {
	claudePart := convertOpenAIContentPartToClaudePartRaw(part)
	if len(claudePart) == 0 {
		return ""
	}
	return string(common.AttachCacheControl(claudePart, part))
}

func convertOpenAIImageURLToClaudePart(imageURL string) string {
	if imageURL == "" {
		return ""
	}

	if strings.HasPrefix(imageURL, "data:") {
		parts := strings.SplitN(imageURL, ",", 2)
		if len(parts) != 2 {
			return ""
		}

		mediaTypePart := strings.SplitN(parts[0], ";", 2)[0]
		mediaType := strings.TrimPrefix(mediaTypePart, "data:")
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}

		imagePart := []byte(`{"type":"image","source":{"type":"base64","media_type":"","data":""}}`)
		imagePart, _ = sjson.SetBytes(imagePart, "source.media_type", mediaType)
		imagePart, _ = sjson.SetBytes(imagePart, "source.data", parts[1])
		return string(imagePart)
	}

	imagePart := []byte(`{"type":"image","source":{"type":"url","url":""}}`)
	imagePart, _ = sjson.SetBytes(imagePart, "source.url", imageURL)
	return string(imagePart)
}

func convertOpenAIToolResultContent(content gjson.Result) (string, bool) {
	if !content.Exists() {
		return "", false
	}

	if content.Type == gjson.String {
		return content.String(), false
	}

	if content.IsArray() {
		claudeParts := make([][]byte, 0, 4)
		droppedEmptyText := false
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Type == gjson.String {
				if strings.TrimSpace(part.String()) == "" {
					droppedEmptyText = true
					return true
				}
				textPart := []byte(`{"type":"text","text":""}`)
				textPart, _ = sjson.SetBytes(textPart, "text", part.String())
				claudeParts = append(claudeParts, textPart)
				return true
			}

			if claudePart := convertOpenAIContentPartToClaudePartRaw(part); len(claudePart) > 0 {
				claudeParts = append(claudeParts, claudePart)
			} else if part.Get("type").String() == "text" {
				droppedEmptyText = true
			}
			return true
		})

		if len(claudeParts) > 0 || len(content.Array()) == 0 {
			return string(common.JoinRawArray(claudeParts)), true
		}
		if droppedEmptyText {
			return "", false
		}

		return content.Raw, false
	}

	if content.IsObject() {
		if claudePart := convertOpenAIContentPartToClaudePartRaw(content); len(claudePart) > 0 {
			return string(common.JoinRawArray([][]byte{claudePart})), true
		}
		return content.Raw, false
	}

	return content.Raw, false
}

// ConvertOpenAIRequestToClaudeChecked preserves the legacy conversion and reports emptied user turns.
func ConvertOpenAIRequestToClaudeChecked(modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	return convertChatRequestChecked(context.Background(), modelName, rawJSON, stream)
}

func convertChatRequestChecked(ctx context.Context, modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	var drops common.UserTurnDrops
	body := convertOpenAIRequestToClaude(ctx, modelName, rawJSON, stream, false, &drops)
	return body, drops.Err()
}

// ConvertOpenAIRequestToClaudeWithCompatChecked preserves the legacy conversion and reports emptied user turns.
func ConvertOpenAIRequestToClaudeWithCompatChecked(modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	return ConvertChatWithCompatCheckedContext(context.Background(), modelName, rawJSON, stream)
}

// ConvertChatWithCompatCheckedContext preserves reasoning and request-scoped placement.
func ConvertChatWithCompatCheckedContext(ctx context.Context, modelName string, rawJSON []byte, stream bool) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var drops common.UserTurnDrops
	body := convertOpenAIRequestToClaude(ctx, modelName, rawJSON, stream, true, &drops)
	return body, drops.Err()
}
