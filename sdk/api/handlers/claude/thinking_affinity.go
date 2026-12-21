package claude

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

// Keep only opaque digests and internal auth IDs. A caller can never seed
// an account pin by putting a new signature in the request.
type thinkingKey struct {
	caller, model string
	digest        [sha256.Size]byte
}
type thinkingEntry struct {
	key     thinkingKey
	id      string
	expires time.Time
}
type thinkingCache struct {
	mu      sync.Mutex
	entries map[thinkingKey]*list.Element
	order   list.List
}

func (s *thinkingCache) account(key thinkingKey, setID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if e := s.entries[key]; e != nil {
		entry := e.Value.(thinkingEntry)
		if now.Before(entry.expires) {
			if setID == "" {
				return entry.id
			}
			if entry.id != setID {
				return entry.id
			}
		}
		s.order.Remove(e)
		delete(s.entries, key)
	}
	if setID == "" {
		return ""
	}
	if s.entries == nil {
		s.entries = make(map[thinkingKey]*list.Element)
	}
	if s.order.Len() >= 65536 {
		delete(s.entries, s.order.Remove(s.order.Front()).(thinkingEntry).key)
	}
	s.entries[key] = s.order.PushBack(thinkingEntry{key, setID, now.Add(time.Hour)})
	return setID
}

type thinkingTurn struct {
	cache    *thinkingCache
	key      thinkingKey
	mu       sync.Mutex
	selected string
	index    int64
	digest   hash.Hash
	nonempty bool
}

const thinkingPinKey = "claude.thinking.pinned"
const thinkingIssuerGone = "claude.thinking.issuerGone"
const thinkingSingle = "claude.thinking.single"

func (h *ClaudeCodeAPIHandler) thinkingContext(ctx context.Context, c *gin.Context, model string, body []byte) (context.Context, *thinkingTurn) {
	if os.Getenv("CLAUDE_THINKING_AFFINITY") != "true" || model == "" || len(model) > 256 {
		return ctx, nil
	}
	caller := session.CallerScope(c.GetString("userApiKey"))
	if caller == "" {
		return ctx, nil
	}
	if h.BaseAPIHandler != nil && h.AuthManager != nil && c.Request != nil && h.AuthManager.IsolationEnabled() {
		scope := coreauth.AccessScopeFromContext(h.AuthManager.NewAccessRequest(c.Request.Context()))
		c.Set(thinkingSingle, scope.SingleClaudeAccount())
	}
	t := &thinkingTurn{cache: &h.thinking, key: thinkingKey{caller: caller, model: model}}
	if bytes.Contains(body, []byte("signature")) {
		history := gjson.GetBytes(body, "messages").Array()
		checked := 0
	outer:
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Get("role").Str != "assistant" {
				continue
			}
			blocks := history[i].Get("content").Array()
			for j := len(blocks) - 1; j >= 0; j-- {
				sig := blocks[j].Get("signature").Str
				if sig == "" || blocks[j].Get("type").Str != "thinking" {
					continue
				}
				t.key.digest = sha256.Sum256([]byte(sig))
				if id := t.cache.account(t.key, ""); id != "" {
					ctx = handlers.WithPinnedAuthID(ctx, id)
					c.Set(thinkingPinKey, true)
					if h.BaseAPIHandler != nil && h.AuthManager != nil {
						a, ok := h.AuthManager.GetByID(id)
						if !ok || a == nil || a.Disabled || a.Status == coreauth.StatusDisabled {
							c.Set(thinkingIssuerGone, true)
						}
					}
					break outer
				}
				checked++
				if checked >= 8 {
					break outer
				}
			}
		}
	}
	return handlers.WithSelectedAuthIDCallback(ctx, t.selectAuth), t
}

func (t *thinkingTurn) selectAuth(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.selected = id
}

func (t *thinkingTurn) remember(digest [sha256.Size]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.selected != "" {
		key := t.key
		key.digest = digest
		t.cache.account(key, t.selected)
	}
}

func (t *thinkingTurn) observe(event gjson.Result) {
	if t == nil {
		return
	}
	index := event.Get("index")
	switch event.Get("type").Str {
	case "message":
		for _, block := range event.Get("content").Array() {
			if sig := block.Get("signature").Str; sig != "" && block.Get("type").Str == "thinking" {
				t.remember(sha256.Sum256([]byte(sig)))
			}
		}
	case "content_block_start":
		t.digest = nil
		if index.Type != gjson.Number || event.Get("content_block.type").Str != "thinking" {
			return
		}
		t.index = index.Int()
		t.digest = sha256.New()
		sig := event.Get("content_block.signature").Str
		t.nonempty = sig != ""
		t.digest.Write([]byte(sig))
	case "content_block_delta":
		if t.digest != nil && index.Type == gjson.Number && index.Int() == t.index && event.Get("delta.type").Str == "signature_delta" {
			sig := event.Get("delta.signature").Str
			t.nonempty = t.nonempty || sig != ""
			t.digest.Write([]byte(sig))
		}
	case "content_block_stop":
		if t.digest != nil && index.Type == gjson.Number && index.Int() == t.index {
			if t.nonempty {
				t.remember([sha256.Size]byte(t.digest.Sum(nil)))
			}
			t.digest = nil
		}
	}
}

// Preserve the user-facing Retry-After contract. Only a typed shared quota
// event can signal the gateway; ordinary throttling never qualifies.
func writeThinkingQuota(c *gin.Context, msg *interfaces.ErrorMessage, status int) {
	headers := c.Writer.Header()
	headers.Del("X-Cpa-Claude-Quota")
	headers.Del("X-Cpa-Claude-Reset")
	headers.Del("X-Cpa-Claude-Binding")
	if os.Getenv("CLAUDE_THINKING_AFFINITY") != "true" || msg == nil || msg.DirectResponse || c.GetString("userApiKey") == "" {
		return
	}
	if c.GetBool(thinkingIssuerGone) && status >= 500 {
		headers.Set("X-Cpa-Claude-Binding", "issuer_unavailable")
		return
	}
	if status != http.StatusTooManyRequests {
		return
	}
	var shared interface{ ClaudeQuotaWindow() string }
	var retry interface{ RetryAfter() *time.Duration }
	if !errors.As(msg.Error, &shared) || !errors.As(msg.Error, &retry) {
		return
	}
	window := shared.ClaudeQuotaWindow()
	delay := retry.RetryAfter()
	if window == "" || delay == nil || *delay <= 0 {
		return
	}
	if c.GetBool(thinkingSingle) && window != "pool" {
		window = "pool-" + window
	} else if c.GetBool(thinkingPinKey) && !c.GetBool(thinkingSingle) {
		window = "account-" + window
	}
	headers.Set("X-Cpa-Claude-Quota", window)
	headers.Set("X-Cpa-Claude-Reset", strconv.FormatInt(time.Now().Add(*delay).Unix()+1, 10))
}
