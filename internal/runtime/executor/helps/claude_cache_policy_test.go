package helps

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestLimitClaudeCacheControlsTracksCallerBlocks(t *testing.T) {
	original := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`)
	converted := []byte(`{"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"prefix"},{"type":"text","text":"x","cache_control":{"type":"ephemeral"}},{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`)
	got, err := LimitClaudeCacheControls(original, converted)
	if err != nil {
		t.Fatal(err)
	}
	var marks int
	WalkClaudeCacheBlocks(got, func(path, role string, b gjson.Result) {
		if cc := b.Get("cache_control"); cc.Exists() {
			marks++
			if role != "user" || path != "messages.0.content.2" || cc.Raw != `{"type":"ephemeral"}` {
				t.Errorf("unexpected mark on %s", path)
			}
		}
	})
	if marks != 1 || gjson.GetBytes(got, "messages.0.content.0.text").String() != "prefix" {
		t.Fatal("cache edit changed the wrong block")
	}
}
