package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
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
	if !HasOfficialClaudeCatalog(auth) {
		return nil, fmt.Errorf("official Claude model catalog requires a native OAuth credential")
	}
	key, _ := claudeCreds(auth)
	client := *helps.NewUtlsHTTPClient(ctx, e.cfg, auth, 0)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

	fetch := func(path string, result any) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com"+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Anthropic-Beta", claudeOAuthBeta)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() {
			if errClose := resp.Body.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close Claude model catalog response")
			}
		}()
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, fmt.Errorf("Claude model catalog returned HTTP %d", resp.StatusCode)
		}
		const maxCatalogBytes = 2 << 20
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
		if err != nil {
			return resp.StatusCode, err
		}
		if len(data) > maxCatalogBytes {
			return resp.StatusCode, fmt.Errorf("Claude model catalog exceeds response size limit")
		}
		return resp.StatusCode, json.Unmarshal(data, result)
	}

	canonical := make(map[string]claudeOfficialModel)
	last := ""
	hasFable := false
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
		if _, err := fetch(path, &page); err != nil {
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
				hasFable = hasFable || model.isFable()
			}
		}
		if !*page.HasMore {
			break
		}
		if page.LastID == "" || page.LastID == last {
			return nil, fmt.Errorf("Claude model catalog did not advance the cursor")
		}
		last = page.LastID
	}

	// The Models API includes credit-only Fable models even for a Pro account
	// with credits disabled. Resolve the account's access on the same transport.
	if hasFable {
		access, err := claudeFableAccess(fetch)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			log.WithError(err).Warn("Claude Fable access could not be confirmed; omitting Fable from this refresh")
		}
		maps.DeleteFunc(canonical, func(id string, m claudeOfficialModel) bool {
			return m.isFable() && !access.family && !access.models[id]
		})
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
		// An upstream snapshot can outlive its embedded definition. Only infer
		// manual budgets when the catalog explicitly describes a budget-only model.
		const minBudget = 1024
		if info.Thinking == nil && model.MaxTokens > minBudget {
			capability := gjson.GetBytes(model.Wire, "capabilities.thinking")
			if capability.Get("supported").Type == gjson.True &&
				capability.Get("types.enabled.supported").Type == gjson.True &&
				capability.Get("types.adaptive.supported").Type == gjson.False {
				info.Thinking = &registry.ThinkingSupport{
					Min: minBudget, Max: model.MaxTokens - 1,
					ZeroAllowed: capability.Get("types.disabled.supported").Type == gjson.True,
				}
			}
		}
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
		if status, err := fetch("/v1/models/"+url.PathEscape(alias), &target); err != nil {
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

func (m claudeOfficialModel) isFable() bool {
	return strings.EqualFold(m.Line, "fable") || strings.HasPrefix(m.ID, "claude-fable-")
}

type fableGrant struct {
	family bool
	models map[string]bool
}

func claudeFableAccess(fetch func(string, any) (int, error)) (fableGrant, error) {
	var profile struct {
		Organization struct {
			Type string `json:"organization_type"`
			Seat string `json:"seat_tier"`
		} `json:"organization"`
	}
	if _, err := fetch("/api/oauth/profile", &profile); err != nil {
		return fableGrant{}, err
	}
	switch profile.Organization.Type {
	case "claude_max", "claude_ultra":
		return fableGrant{family: true}, nil
	case "claude_free":
		return fableGrant{}, nil
	case "claude_team", "claude_enterprise":
		if profile.Organization.Seat == "premium" {
			return fableGrant{family: true}, nil
		}
	}
	// A scoped weekly Fable allowance includes plan or temporary promotional
	// access. A spent weekly quota still represents a supported model.
	var usage struct {
		Limits []struct {
			Kind  string `json:"kind"`
			Scope struct {
				Model struct {
					ID   string `json:"id"`
					Name string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
		Extra struct {
			Enabled bool   `json:"is_enabled"`
			CanPay  string `json:"credits_can_pay"`
		} `json:"extra_usage"`
	}
	if _, err := fetch("/api/oauth/usage", &usage); err != nil {
		return fableGrant{}, err
	}
	if usage.Extra.Enabled && usage.Extra.CanPay != "no" {
		return fableGrant{family: true}, nil
	}
	grant := fableGrant{models: make(map[string]bool)}
	for _, limit := range usage.Limits {
		if limit.Kind != "weekly_scoped" {
			continue
		}
		model := limit.Scope.Model
		if model.ID == "fable" || (model.ID == "" && strings.EqualFold(model.Name, "Fable")) {
			grant.family = true
		}
		if model.ID != "" {
			grant.models[model.ID] = true
		}
	}
	return grant, nil
}
