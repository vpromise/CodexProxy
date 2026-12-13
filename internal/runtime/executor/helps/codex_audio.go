package helps

import (
	"bytes"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// NormalizeCodexAudioPair adapts inline audio for the ChatGPT Codex backend
// before payload rules. Custom Responses backends retain their own wire shape.
func NormalizeCodexAudioPair(baseURL string, original, working []byte) ([]byte, []byte) {
	mayHaveAudio := func(body []byte) bool {
		return bytes.Contains(body, []byte("input_audio")) || bytes.Contains(body, []byte(`\u`))
	}
	if !mayHaveAudio(original) && !mayHaveAudio(working) {
		return original, working
	}
	target, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || !strings.EqualFold(strings.TrimSuffix(target.Hostname(), "."), "chatgpt.com") ||
		(target.Path != "/backend-api/codex" && !strings.HasPrefix(target.Path, "/backend-api/codex/")) {
		return original, working
	}
	return normalizeCodexInputAudio(original), normalizeCodexInputAudio(working)
}

func normalizeCodexInputAudio(body []byte) []byte {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}
	// Copy untouched spans once, even when several large recordings are present.
	var out bytes.Buffer
	offset := 0
	input.ForEach(func(_, item gjson.Result) bool {
		content := item.Get("content")
		if !content.IsArray() {
			return true
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").String() != "input_audio" || strings.TrimSpace(part.Get("audio_url").String()) != "" {
				return true
			}
			value := func(paths ...string) string {
				for _, path := range paths {
					if v := part.Get(path); v.Type == gjson.String && strings.TrimSpace(v.Str) != "" {
						return strings.TrimSpace(v.Str)
					}
				}
				return ""
			}
			data := value("input_audio.data", "data")
			if data == "" || part.Index < offset || part.Index+len(part.Raw) > len(body) {
				return true
			}
			if len(data) < 5 || !strings.EqualFold(data[:5], "data:") {
				format := value("input_audio.format", "input_audio.mime_type", "format", "mime_type")
				data = "data:" + codexAudioMIME(format) + ";base64," + data
			}
			replacement, err := sjson.Set(`{"type":"input_audio"}`, "audio_url", data)
			if err == nil {
				out.Write(body[offset:part.Index])
				out.WriteString(replacement)
				offset = part.Index + len(part.Raw)
			}
			return true
		})
		return true
	})
	if offset == 0 {
		return body
	}
	out.Write(body[offset:])
	return out.Bytes()
}

func codexAudioMIME(format string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "":
		return "audio/wav"
	case "mp3":
		return "audio/mpeg"
	case "m4a":
		return "audio/mp4"
	case "pcm16":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	}
	if strings.Contains(format, "/") {
		return format
	}
	return "audio/" + format
}
