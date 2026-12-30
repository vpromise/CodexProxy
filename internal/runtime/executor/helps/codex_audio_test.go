package helps

import (
	"bytes"
	"testing"

	"github.com/tidwall/gjson"
)

func TestCodexAudioPairBackendAndOrdering(t *testing.T) {
	const raw = ` { "input":[{"type":"message","content":[{"type":"input_image","image_url":"keep"},{"type":"input_audio","input_audio":{"data":"AQI=","format":"MP3"}},{"type":"input_audio","format":"wav","data":"AwQ="}]},{"content":[{"type":"input_audio","data":"data:audio/flac;base64,AQ=="},{"type":"input_audio","audio_url":"keep","data":"ignore"},{"type":"input_audio","data":""}]}], "n":9007199254740993 }`
	for _, base := range []string{"https://api.openai.com.invalid/v1", "https://a.b.api.openai.com", "https://-us.api.openai.com", "ftp://api.openai.com", "https://chatgpt.com.invalid/backend-api/codex", "https://chatgpt.com/other"} {
		a, b := NormalizeCodexAudioPair(base, []byte(raw), []byte(raw))
		if string(a) != raw || string(b) != raw {
			t.Fatalf("custom upstream changed %s", base)
		}
	}
	a, b := NormalizeCodexAudioPair("https://chatgpt.com/backend-api/codex/", []byte(raw), []byte(raw))
	if !bytes.Equal(a, b) || !gjson.ValidBytes(a) || gjson.GetBytes(a, "n").Raw != "9007199254740993" {
		t.Fatalf("invalid conversion: %s", a)
	}
	for path, want := range map[string]string{"input.0.content.0.image_url": "keep", "input.0.content.1.audio_url": "data:audio/mpeg;base64,AQI=", "input.0.content.2.audio_url": "data:audio/wav;base64,AwQ=", "input.1.content.0.audio_url": "data:audio/flac;base64,AQ==", "input.1.content.1.audio_url": "keep", "input.1.content.2.data": ""} {
		if got := gjson.GetBytes(a, path); !got.Exists() || got.String() != want {
			t.Errorf("%s got %s, want %s", path, got.Raw, want)
		}
	}
	if gjson.GetBytes(a, "input.0.content.1.input_audio").Exists() || gjson.GetBytes(a, "input.0.content.2.data").Exists() {
		t.Fatal("duplicate audio")
	}
	a[0] = 'x'
	if b[0] == 'x' || !bytes.Equal(b, normalizeCodexInputAudio(b)) {
		t.Fatal("aliased pair or non-idempotent audio conversion")
	}
}

func TestCodexAudioOfficialAPIHosts(t *testing.T) {
	const raw = `{"input":[{"content":[{"type":"input_audio","input_audio":{"data":"AQI=","format":"wav"}}]}]}`
	for _, host := range []string{"https://api.openai.com/v1", "wss://Us-East.api.openai.com.:443/v1"} {
		a, b := NormalizeCodexAudioPair(host, []byte(raw), []byte(raw))
		if !bytes.Equal(a, b) || gjson.GetBytes(a, "input.0.content.0.audio_url").String() != "data:audio/wav;base64,AQI=" {
			t.Fatalf("official host skipped %s", host)
		}
	}
}
