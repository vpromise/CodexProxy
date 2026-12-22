package responses

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func convertToolMedia(t *testing.T, input string, textOnly bool) gjson.Result {
	t.Helper()
	body, err := sdktranslator.Default().TranslateRequestCheckedContext(WithToolMediaRelay(t.Context(), textOnly), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "fixture", []byte(`{"input":[`+input+`]}`), false)
	if err != nil {
		t.Fatal(err)
	}
	return gjson.GetBytes(body, "messages")
}

const mediaCall = `{"type":"function_call","call_id":"c","name":"inspect","arguments":"{}"},`
const mediaResult = `{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"captured"},{"type":"input_image","image_url":"https://example.invalid/tool.png","detail":"original"}]}`

func TestResponsesToolMediaUserBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		merge         bool
	}{
		{"plain", `"continue"`, true},
		{"text parts", `[{"type":"input_text","text":"continue"}]`, true},
		{"blank", `"   "`, false},
		{"image", `[{"type":"input_text","text":"continue"},{"type":"input_image","image_url":"https://example.invalid/user.png"}]`, false},
		{"file", `[{"type":"input_file","file_id":"my-file"}]`, false},
		{"audio", `[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := `{"role":"user","content":` + tc.content + `}`
			input := mediaCall + user + "," + mediaResult
			original := convertToolMedia(t, user, false).Get("0")
			got := convertToolMedia(t, input, false)
			if got.Get("1.tool_call_id").String() != "c" || got.Get("1.content").String() != "captured" || got.Get("2.role").String() != "user" ||
				got.Get("2.content.1.image_url.detail").String() != "high" || strings.Count(got.Raw, "tool.png") != 1 {
				t.Fatal(got.Raw)
			}
			if tc.merge {
				if got.Get("#").Int() != 3 || got.Get("2.content.2.text").String() != "continue" {
					t.Fatal(got.Raw)
				}
			} else if got.Get("#").Int() != 4 || got.Get("3").Raw != original.Raw {
				t.Fatal(got.Raw)
			}
			filtered := convertToolMedia(t, input, true)
			if filtered.Get("#").Int() != 3 || filtered.Get("2").Raw != original.Raw || strings.Contains(filtered.Raw, "tool.png") {
				t.Fatal(filtered.Raw)
			}
		})
	}
}

func TestResponsesToolMediaRepeatedIDAndOrphan(t *testing.T) {
	encoded, _ := json.Marshal(`[{"type":"input_image","image_url":"https://example.invalid/second.png"}]`)
	input := mediaCall + mediaResult + `,
		{"type":"custom_tool_call","call_id":"c","name":"view","input":"x"},
		{"type":"custom_tool_call_output","call_id":"c","output":` + string(encoded) + `},
		{"type":"function_call_output","call_id":"orphan","output":{"type":"input_image","image_url":"https://example.invalid/orphan.png"}}`
	got := convertToolMedia(t, input, false)
	if got.Get("#.role").Raw != `["assistant","tool","user","assistant","tool","user","user"]` || got.Get("4.content").Type != gjson.String || got.Get("4.content").String() == "" {
		t.Fatal(got.Raw)
	}
	for path, name := range map[string]string{"2.content.1": "tool.png", "5.content.1": "second.png", "6.content.0": "orphan.png"} {
		if !strings.HasSuffix(got.Get(path+".image_url.url").String(), name) || strings.Count(got.Raw, name) != 1 {
			t.Fatal(got.Raw)
		}
	}
	filtered := convertToolMedia(t, input, true)
	if strings.Contains(filtered.Raw, "image_url") || strings.Count(filtered.Raw, toolImageOmitted) != 3 {
		t.Fatal(filtered.Raw)
	}
}

func TestResponsesToolMediaParallelResultsAndReminder(t *testing.T) {
	input := mediaCall + `{"type":"function_call","call_id":"b","name":"status","arguments":"{}"},` + mediaResult + `,
		{"role":"user","content":"reminder"},
		{"type":"function_call_output","call_id":"b","output":"ok"}`
	got := convertToolMedia(t, input, false)
	if got.Get("#.role").Raw != `["assistant","tool","tool","user"]` || got.Get("1.tool_call_id").String() != "c" || got.Get("2.tool_call_id").String() != "b" ||
		got.Get("3.content.1.text").String() != "Tool call c:" || !strings.HasSuffix(got.Get("3.content.2.image_url.url").String(), "tool.png") || got.Get("3.content.3.text").String() != "reminder" {
		t.Fatal(got.Raw)
	}
}

func TestResponsesToolMediaPreservesOpaqueTextAndChecksAttachments(t *testing.T) {
	for _, raw := range []string{`[{"type":"input_image","image_url":"relative.png"}]`, `[{"type":"file","name":"readme"}]`, `[{"type":"input_image","image_url":"https://example.invalid/a.png"},42]`} {
		encoded, _ := json.Marshal(raw)
		got := convertToolMedia(t, mediaCall+fmt.Sprintf(`{"type":"function_call_output","call_id":"c","output":%s}`, encoded), false)
		if got.Get("#").Int() != 2 || got.Get("1.content").String() != raw {
			t.Fatal(got.Raw)
		}
	}
	for _, input := range []string{
		mediaCall + mediaResult + `,{"role":"user","content":[{"type":"input_file","file_url":"https://example.invalid/file"}]}`,
		mediaCall + `{"type":"function_call_output","call_id":"c","output":[{"type":"input_file","file_id":"file"},{"type":"input_image","file_id":"image"}]}`,
	} {
		_, err := convertResponsesChatCheckedContext(WithToolMediaRelay(t.Context(), false), "fixture", []byte(`{"input":[`+input+`]}`), false)
		var unsupported *translatorcommon.UnsupportedPartError
		if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
			t.Fatalf("lost attachment: %v", err)
		}
	}
}

func TestResponsesToolMediaIsRequestScoped(t *testing.T) {
	raw := []byte(`{"input":[` + mediaCall + mediaResult + `]}`)
	for _, mode := range []string{"relay", "inline", "text-only", "inline"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if mode != "inline" {
				ctx = WithToolMediaRelay(ctx, mode == "text-only")
			}
			out, err := sdktranslator.Default().TranslateRequestCheckedContext(ctx, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatOpenAI, "fixture", raw, false)
			if err != nil {
				t.Fatal(err)
			}
			messages := gjson.GetBytes(out, "messages")
			if messages.Get("1.content").IsArray() != (mode == "inline") ||
				messages.Get("2.content.1.image_url").Exists() != (mode == "relay") ||
				strings.Contains(messages.Raw, "tool.png") != (mode != "text-only") {
				t.Fatal(messages.Raw)
			}
		})
	}
}

func TestResponsesToolMediaDirectoryListingAndFile(t *testing.T) {
	listing := `[{"type":"file","name":"readme"}]`
	got := convertToolMedia(t, mediaCall+`{"type":"function_call_output","call_id":"c","output":`+listing+`}`, false)
	if got.Get("#").Int() != 2 || got.Get("1.content").String() != listing {
		t.Fatal(got.Raw)
	}
	for _, textOnly := range []bool{true, false} {
		got = convertToolMedia(t, mediaCall+`{"type":"function_call_output","call_id":"c","output":{"type":"file","file":{"file_id":"doc-1","filename":"report.pdf"}}}`, textOnly)
		if got.Get("1.content").Type != gjson.String || got.Get("2.content.1.file.file_id").String() != "doc-1" || strings.Count(got.Raw, "doc-1") != 1 {
			t.Fatal(got.Raw)
		}
	}
}
