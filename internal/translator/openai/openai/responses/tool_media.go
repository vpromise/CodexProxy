package responses

import (
	"context"
	"strings"

	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type toolMediaMode uint8

const (
	inlineToolMedia toolMediaMode = iota
	relayToolMedia
	omitToolImages
)

type toolMediaKey struct{}

// WithToolMediaRelay opts a Responses-to-Chat compatibility request into
// string-only tool messages. Native routes and direct SDK conversions keep
// their existing media layout.
func WithToolMediaRelay(ctx context.Context, textOnly bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := relayToolMedia
	if textOnly {
		mode = omitToolImages
	}
	return context.WithValue(ctx, toolMediaKey{}, mode)
}

func convertResponsesChatCheckedContext(ctx context.Context, model string, raw []byte, stream bool) ([]byte, error) {
	mode, _ := ctx.Value(toolMediaKey{}).(toolMediaMode)
	var drops translatorcommon.UserTurnDrops
	body := convertOpenAIResponsesRequestToOpenAIChatCompletions(model, raw, stream, &drops, mode)
	return body, drops.Err()
}

// Accept encoded arrays only through the existing strict validator. In
// particular a string containing a directory listing must remain opaque.
func responsesToolMediaParts(output gjson.Result, drops *translatorcommon.UserTurnDrops) [][]byte {
	if output.Type == gjson.String {
		return chatToolOutputImageParts(output)
	}
	if !output.IsArray() && !output.IsObject() {
		return nil
	}
	items := output.Array()
	var hasMedia bool
	for _, item := range items {
		kind := item.Get("type").String()
		if kind == "input_image" || kind == "image_url" || isToolFile(item) {
			hasMedia = true
			break
		}
	}
	if !hasMedia {
		return nil
	}
	parts := make([][]byte, 0, len(items))
	for _, item := range items {
		kind := item.Get("type").String()
		switch kind {
		case "input_file", "file":
			if !isToolFile(item) {
				parts = append(parts, chatToolOutputFallbackPart(item))
				continue
			}
			if kind == "file" && item.Get("file").IsObject() {
				item = item.Get("file")
			}
			file, ok := responsesInputFileToChatPart(item)
			if !ok {
				drops.Reject(kind)
				return nil
			}
			parts = append(parts, file)
		case "input_image", "image_url":
			if _, _, ok := chatToolOutputImageFields(item); !ok {
				drops.Reject(kind)
				return nil
			}
			parts = append(parts, chatToolOutputContentPart(item))
		case "input_text", "output_text", "text":
			if item.Get("text").Type == gjson.String {
				parts = append(parts, chatToolOutputContentPart(item))
			} else {
				parts = append(parts, chatToolOutputFallbackPart(item))
			}
		default:
			parts = append(parts, chatToolOutputFallbackPart(item))
		}
	}
	return parts
}

// A structured directory entry with type=file and only a name is ordinary data.
func isToolFile(item gjson.Result) bool {
	kind := item.Get("type").String()
	return kind == "input_file" || kind == "file" &&
		(item.Get("file").IsObject() || item.Get("file_id").Exists() || item.Get("file_data").Exists())
}

// The local translator appends paired tools immediately and defers ordinary
// messages. Indexing by that stable position also handles repeated call IDs.
type toolMediaRelay struct {
	byMessage map[int][][]byte
	mergeable []bool
}

func (r *toolMediaRelay) setOutput(msg []byte, parts [][]byte, position int, paired bool, mode toolMediaMode) []byte {
	var text []string
	var media [][]byte
	for i, part := range parts {
		switch gjson.GetBytes(part, "type").String() {
		case "image_url":
			if mode == omitToolImages {
				text = append(text, toolImageOmitted)
				if !paired {
					parts[i] = relayText(toolImageOmitted)
				}
				continue
			}
			media = append(media, part)
		case "file":
			media = append(media, part)
		default:
			text = append(text, gjson.GetBytes(part, "text").String())
		}
	}
	if !paired {
		return translatorcommon.SetRawArrayItems(msg, "content", parts)
	}
	separator := "\n"
	if mode == omitToolImages {
		separator = "\n\n"
	}
	joined := strings.Join(text, separator)
	if len(media) > 0 {
		if r.byMessage == nil {
			r.byMessage = make(map[int][][]byte)
		}
		r.byMessage[position] = media
		if strings.TrimSpace(joined) == "" {
			joined = "[Tool returned attachments in the following user message.]"
		}
	}
	msg, _ = sjson.SetBytes(msg, "content", joined)
	return msg
}

const toolImageOmitted = "[image omitted: unsupported by upstream]"

func relayText(text string) []byte {
	part, _ := sjson.SetBytes([]byte(`{"type":"text"}`), "text", text)
	return part
}

func isTextOnlyUserTurn(content gjson.Result) bool {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String()) != ""
	}
	if !content.IsArray() {
		return false
	}
	hasText := false
	for _, part := range content.Array() {
		switch part.Get("type").String() {
		case "input_text", "output_text", "":
			if strings.TrimSpace(part.Get("text").String()) != "" {
				hasText = true
			}
		default:
			return false
		}
	}
	return hasText
}

// Insert only after all contiguous results. A following real user attachment
// must remain separate, even if its accompanying text looks like a notice.
func (r *toolMediaRelay) insert(messages [][]byte) [][]byte {
	if len(r.byMessage) == 0 {
		return messages
	}
	out := make([][]byte, 0, len(messages)+len(r.byMessage))
	user := 0
	for i := 0; i < len(messages); {
		role := gjson.GetBytes(messages[i], "role").String()
		if role != "tool" {
			if role == "user" {
				user++
			}
			out = append(out, messages[i])
			i++
			continue
		}
		start := i
		for i < len(messages) && gjson.GetBytes(messages[i], "role").String() == "tool" {
			out = append(out, messages[i])
			i++
		}
		var items [][]byte
		images, files := false, false
		for j := start; j < i; j++ {
			parts := r.byMessage[j]
			if len(parts) == 0 {
				continue
			}
			if i-start > 1 {
				id := gjson.GetBytes(messages[j], "tool_call_id").String()
				items = append(items, relayText("Tool call "+id+":"))
			}
			for _, part := range parts {
				if gjson.GetBytes(part, "type").String() == "file" {
					files = true
				} else {
					images = true
				}
				items = append(items, part)
			}
		}
		if len(items) == 0 {
			continue
		}
		notice := "Images returned by the preceding tool call(s):"
		if files && images {
			notice = "Media returned by the preceding tool call(s):"
		} else if files {
			notice = "Documents returned by the preceding tool call(s):"
		}
		items = append([][]byte{relayText(notice)}, items...)
		msg := []byte(`{"role":"user"}`)
		if i < len(messages) && gjson.GetBytes(messages[i], "role").String() == "user" && user < len(r.mergeable) && r.mergeable[user] {
			msg = messages[i]
			content := gjson.GetBytes(msg, "content")
			if content.Type == gjson.String {
				items = append(items, relayText(content.String()))
			} else {
				for _, part := range content.Array() {
					items = append(items, []byte(part.Raw))
				}
			}
			user++
			i++
		}
		out = append(out, translatorcommon.SetRawArrayItems(msg, "content", items))
	}
	return out
}
