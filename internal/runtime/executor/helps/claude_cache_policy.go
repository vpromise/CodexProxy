package helps

import (
	"bytes"
	"fmt"
	"net/http"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// WalkClaudeCacheBlocks visits tools, system, message content and automatic caching.
func WalkClaudeCacheBlocks(payload []byte, visit func(path, role string, block gjson.Result)) {
	if tools := gjson.GetBytes(payload, "tools"); tools.IsArray() {
		tools.ForEach(func(idx, item gjson.Result) bool {
			visit(fmt.Sprintf("tools.%d", int(idx.Int())), "tool", item)
			return true
		})
	}
	if system := gjson.GetBytes(payload, "system"); system.IsArray() {
		system.ForEach(func(idx, item gjson.Result) bool {
			visit(fmt.Sprintf("system.%d", int(idx.Int())), "system", item)
			return true
		})
	}
	if messages := gjson.GetBytes(payload, "messages"); messages.IsArray() {
		messages.ForEach(func(msgIdx, message gjson.Result) bool {
			content := message.Get("content")
			if !content.IsArray() {
				return true
			}
			role := message.Get("role").String()
			content.ForEach(func(itemIdx, item gjson.Result) bool {
				visit(fmt.Sprintf("messages.%d.content.%d", int(msgIdx.Int()), int(itemIdx.Int())), role, item)
				return true
			})
			return true
		})
	}
	if top := gjson.GetBytes(payload, "cache_control"); top.IsObject() {
		visit("", "automatic", gjson.Parse(`{"cache_control":`+top.Raw+`}`))
	}
}

// LimitClaudeCacheControls removes implicit writes after request conversion.
// Existing breakpoints follow their original blocks, never a numeric index:
// conversion can insert system messages or prepend extra content. A removed
// breakpoint is never recreated on a different or missing block.
func LimitClaudeCacheControls(original, body []byte) ([]byte, error) {
	mayHaveControls := func(data []byte) bool {
		return bytes.Contains(data, []byte("cache_control")) || bytes.Contains(data, []byte(`\u`))
	}
	if bytes.Equal(original, body) || !mayHaveControls(body) {
		return body, nil
	}
	type anchor struct{ role, kind, value string }
	key := func(path, role string, block gjson.Result) anchor {
		if path == "" {
			return anchor{kind: "automatic"}
		}
		if block.Get("type").String() == "text" && block.Get("text").Type == gjson.String {
			return anchor{role, "text", block.Get("text").Str}
		}
		raw := block.Raw
		if block.Get("cache_control").Exists() {
			raw, _ = sjson.Delete(raw, "cache_control")
		}
		return anchor{role, "block", raw}
	}
	// Track unmarked duplicates too, so identical text in an earlier turn
	// cannot acquire a later turn's cache lifetime.
	allowed := make(map[anchor][]string)
	if mayHaveControls(original) {
		WalkClaudeCacheBlocks(original, func(path, role string, block gjson.Result) {
			k := key(path, role, block)
			allowed[k] = append(allowed[k], block.Get("cache_control").Raw)
		})
	}
	// Determine multiplicity before assigning any TTL. A deletion can shift
	// every later occurrence of the same text, even if the first index survives.
	type mark struct {
		path, raw string
		key       anchor
		index     int
	}
	var marks []mark
	seen := make(map[anchor]int)
	WalkClaudeCacheBlocks(body, func(path, role string, block gjson.Result) {
		var k anchor
		if len(allowed) != 0 {
			k = key(path, role, block)
		}
		index := seen[k]
		seen[k]++
		if current := block.Get("cache_control"); current.Exists() {
			if path != "" {
				path += "."
			}
			marks = append(marks, mark{path + "cache_control", current.Raw, k, index})
		}
	})
	// When duplicates disappear, retain only exact surviving caller marks,
	// at most as often as they appeared. Added duplicates are ambiguous.
	remaining := make(map[anchor]map[string]int)
	for _, m := range marks {
		entries := allowed[m.key]
		var want string
		switch {
		case seen[m.key] == len(entries):
			want = entries[m.index]
		case seen[m.key] < len(entries):
			if remaining[m.key] == nil {
				counts := make(map[string]int)
				for _, entry := range entries {
					counts[entry]++
				}
				remaining[m.key] = counts
			}
			if remaining[m.key][m.raw] > 0 {
				remaining[m.key][m.raw]--
				want = m.raw
			}
		}
		if m.raw == want {
			continue
		}
		var editErr error
		if want == "" {
			body, editErr = sjson.DeleteBytes(body, m.path)
		} else {
			body, editErr = sjson.SetRawBytes(body, m.path, []byte(want))
		}
		if editErr != nil {
			return nil, cliproxyauth.NewRequestScopedError("cannot preserve caller cache settings", http.StatusInternalServerError)
		}
	}
	return body, nil
}
