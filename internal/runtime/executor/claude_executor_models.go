package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

var datedClaudeModelID = regexp.MustCompile(`^(claude-[a-z0-9.-]+)-[0-9]{8}$`)

// HasOfficialClaudeCatalog identifies first-party OAuth credentials with a
// catalog endpoint. Configured compatible gateways keep their own model lists.
func HasOfficialClaudeCatalog(auth *cliproxyauth.Auth) bool {
	if !UsesOfficialClaudeCatalog(auth) {
		return false
	}
	key, _ := claudeCreds(auth)
	return key != ""
}

// UsesOfficialClaudeCatalog keeps first-party accounts awaiting a token out of the static catalog.
func UsesOfficialClaudeCatalog(auth *cliproxyauth.Auth) bool {
	if auth == nil || auth.AuthKind() != cliproxyauth.AuthKindOAuth || !strings.EqualFold(auth.Provider, "claude") {
		return false
	}
	_, base := claudeCreds(auth)
	return base == "" || isAnthropicUpstreamBase(base)
}

type claudeOfficialModel struct {
	Wire        json.RawMessage `json:"-"`
	ID          string          `json:"id"`
	Line        string          `json:"line"`
	DisplayName string          `json:"display_name"`
	CreatedAt   time.Time       `json:"created_at"`
	InputTokens int             `json:"max_input_tokens"`
	MaxTokens   int             `json:"max_tokens"`
}

func (m *claudeOfficialModel) UnmarshalJSON(data []byte) error {
	type model claudeOfficialModel
	if err := json.Unmarshal(data, (*model)(m)); err != nil {
		return err
	}
	m.Wire = append(m.Wire[:0], data...)
	return nil
}

// FetchOfficialModels loads the catalog with the same account and transport
// as inference. The aliases are checked with Anthropic's model lookup.
func (e *ClaudeExecutor) FetchOfficialModels(ctx context.Context, auth *cliproxyauth.Auth) ([]*registry.ModelInfo, error) {
	return e.RefreshOfficialModels(ctx, auth, &helps.ClaudeFableAccess{}, nil)
}

// ClaudeCatalogRateLimit applies to model discovery only, never to inference.
type ClaudeCatalogRateLimit struct {
	Stage      string
	RetryAfter time.Duration
}

func (e *ClaudeCatalogRateLimit) Error() string { return "Claude model catalog returned HTTP 429" }

// RefreshOfficialModels reuses the account's access checks across catalog ticks.
// afterAccess lets the caller withdraw revoked IDs before further alias lookups.
func (e *ClaudeExecutor) RefreshOfficialModels(ctx context.Context, auth *cliproxyauth.Auth, access *helps.ClaudeFableAccess, afterAccess func()) ([]*registry.ModelInfo, error) {
	if !HasOfficialClaudeCatalog(auth) {
		return nil, fmt.Errorf("official Claude model catalog requires a native OAuth credential")
	}
	key, _ := claudeCreds(auth)
	client := *helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

	fetch := func(path string, result any) (int, time.Duration, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com"+path, nil)
		if err != nil {
			return 0, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Anthropic-Beta", claudeOAuthBeta)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		resp, err := client.Do(req)
		if err != nil {
			return 0, 0, err
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close Claude model catalog response")
			}
		}()
		if resp.StatusCode != http.StatusOK {
			wait, _ := helps.ParseClaudeDownstreamRetryAfter(resp.Header, time.Now())
			if resp.StatusCode == http.StatusTooManyRequests && strings.HasPrefix(path, "/v1/models") {
				stage := "models"
				if strings.HasPrefix(path, "/v1/models/") {
					stage = "alias"
				}
				return resp.StatusCode, wait, &ClaudeCatalogRateLimit{Stage: stage, RetryAfter: wait}
			}
			return resp.StatusCode, wait, fmt.Errorf("Claude model catalog returned HTTP %d", resp.StatusCode)
		}
		const maxCatalogBytes = 2 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
		if err != nil {
			return resp.StatusCode, 0, err
		}
		if len(data) > maxCatalogBytes {
			return resp.StatusCode, 0, fmt.Errorf("Claude model catalog exceeds response size limit")
		}
		return resp.StatusCode, 0, json.Unmarshal(data, result)
	}

	canonical := make(map[string]claudeOfficialModel)
	seenCursors := make(map[string]bool)
	last := ""
	var fableIDs []string
	for {
		var page struct {
			Data    []claudeOfficialModel `json:"data"`
			HasMore *bool                 `json:"has_more"`
			LastID  string                `json:"last_id"`
		}
		path := "/v1/models?limit=100"
		if last != "" {
			path += "&after_id=" + url.QueryEscape(last)
		}
		if _, _, err := fetch(path, &page); err != nil {
			return nil, err
		}
		if page.Data == nil || page.HasMore == nil {
			return nil, fmt.Errorf("incomplete Claude model catalog page")
		}
		for _, model := range page.Data {
			if model.ID == "" {
				return nil, fmt.Errorf("Claude model catalog contains an empty ID")
			}
			if strings.HasPrefix(model.ID, "claude-") {
				if _, exists := canonical[model.ID]; exists {
					return nil, fmt.Errorf("Claude model catalog contains a duplicate ID")
				}
				canonical[model.ID] = model
				if model.isFable() {
					fableIDs = append(fableIDs, model.ID)
				}
			}
		}
		if !*page.HasMore {
			break
		}
		if page.LastID == "" || seenCursors[page.LastID] {
			return nil, fmt.Errorf("Claude model catalog did not advance the cursor")
		}
		seenCursors[page.LastID] = true
		last = page.LastID
	}

	// The Models API includes credit-only Fable models even for a Pro account
	// with credits disabled. Resolve the account's access on the same transport.
	if len(fableIDs) > 0 {
		allowed := access.Resolve(ctx, auth.EnsureIndex(), fableIDs, fetch)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if afterAccess != nil {
			afterAccess()
		}
		for _, id := range fableIDs {
			if !allowed[id] {
				delete(canonical, id)
			}
		}
	}

	// Use embedded data only to enrich local inference metadata for known IDs.
	// Membership and alias routing always come from the upstream credential.
	known := make(map[string]*registry.ModelInfo)
	for _, model := range registry.GetClaudeModels() {
		known[model.ID] = model
	}
	models := make([]*registry.ModelInfo, 0, len(canonical))
	add := func(id string, model claudeOfficialModel) {
		info := &registry.ModelInfo{Object: "model", Type: "claude", OwnedBy: "anthropic"}
		if base := known[model.ID]; base != nil {
			*info = *base
		}
		info.ID, info.Name, info.DisplayName = id, model.ID, model.DisplayName
		info.OfficialClaudeModel = model.Wire
		if !model.CreatedAt.IsZero() {
			info.Created = model.CreatedAt.Unix()
		}
		if model.InputTokens > 0 {
			info.ContextLength = model.InputTokens
		}
		if model.MaxTokens > 0 {
			info.MaxCompletionTokens = model.MaxTokens
		}
		info.Thinking = model.thinkingSupport(info)
		models = append(models, info)
	}
	verified := make(map[string]bool)
	for id, model := range canonical {
		add(id, model)
		match := datedClaudeModelID.FindStringSubmatch(id)
		if len(match) == 0 || verified[match[1]] {
			continue
		}
		alias := match[1]
		verified[alias] = true
		if _, exists := canonical[alias]; exists {
			continue
		}
		var target claudeOfficialModel
		if status, _, err := fetch("/v1/models/"+url.PathEscape(alias), &target); err != nil {
			if status != http.StatusNotFound {
				return nil, err
			}
		} else if model, ok := canonical[target.ID]; ok {
			add(alias, model)
		}
	}
	slices.SortFunc(models, func(a, b *registry.ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return models, nil
}

// Keep the inherited limits unless the catalog explicitly establishes a
// different contract. Short aliases share the source definition.
func (m claudeOfficialModel) thinkingSupport(info *registry.ModelInfo) *registry.ThinkingSupport {
	const minBudget = 1024
	capability := gjson.GetBytes(m.Wire, "capabilities.thinking")
	if capability.Get("supported").Type != gjson.True {
		return info.Thinking
	}
	manual := capability.Get("types.enabled.supported").Type
	disabled := capability.Get("types.disabled.supported")
	if info.Thinking == nil {
		// An upstream snapshot can outlive its embedded definition.
		if m.MaxTokens <= minBudget || manual != gjson.True || capability.Get("types.adaptive.supported").Type != gjson.False {
			return nil
		}
		return &registry.ThinkingSupport{Min: minBudget, Max: m.MaxTokens - 1, ZeroAllowed: disabled.Type == gjson.True}
	}
	if len(info.Thinking.Levels) == 0 || manual != gjson.False || !thinking.ClaudeSupportsAdaptiveThinking(info) {
		return info.Thinking
	}
	adaptive := *info.Thinking
	adaptive.Min, adaptive.Max = 0, 0
	adaptive.DynamicAllowed = true
	if disabled.IsBool() {
		adaptive.ZeroAllowed = disabled.Bool()
	}
	return &adaptive
}

func (m claudeOfficialModel) isFable() bool {
	return strings.EqualFold(m.Line, "fable") || strings.HasPrefix(m.ID, "claude-fable-")
}
