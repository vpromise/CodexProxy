package claude

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/tidwall/gjson"
)

func TestClaudeModelsResponseUsesConfiguredDisplayName(t *testing.T) {
	const clientID = "claude-display-name-catalog-test"
	const modelID = "claude-display-name-catalog-test"
	registryRef := registry.GetGlobalRegistry()
	registryRef.RegisterClient(clientID, "claude", []*registry.ModelInfo{{
		ID: modelID, Object: "model", OwnedBy: "test", DisplayName: "Configured Claude Name",
	}})
	t.Cleanup(func() {
		registryRef.UnregisterClient(clientID)
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{}).ClaudeModels(ctx)

	var response struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &response); errUnmarshal != nil {
		t.Fatalf("decode response: %v", errUnmarshal)
	}
	for _, model := range response.Data {
		if model.ID == modelID {
			if model.DisplayName != "Configured Claude Name" {
				t.Fatalf("display_name = %q, want Configured Claude Name", model.DisplayName)
			}
			return
		}
	}
	t.Fatalf("model %q not found in response", modelID)
}

func TestClaudeModelsResponseDisablesModelListCloaking(t *testing.T) {
	const clientID = "claude-disable-model-list-cloaking-test"
	const modelID = "gpt-disable-model-list-cloaking-test"
	registryRef := registry.GetGlobalRegistry()
	registryRef.RegisterClient(clientID, "claude", []*registry.ModelInfo{{
		ID: modelID, Object: "model", OwnedBy: "test",
	}})
	t.Cleanup(func() {
		registryRef.UnregisterClient(clientID)
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	baseHandler := &handlers.BaseAPIHandler{Cfg: &sdkconfig.SDKConfig{
		ClaudeCode: sdkconfig.ClaudeCodeConfig{DisableCloakingModelList: true},
	}}
	NewClaudeCodeAPIHandler(baseHandler).ClaudeModels(ctx)

	var response struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if errUnmarshal := json.Unmarshal(recorder.Body.Bytes(), &response); errUnmarshal != nil {
		t.Fatalf("decode response: %v", errUnmarshal)
	}
	for _, model := range response.Data {
		if model.ID == modelID {
			return
		}
	}
	t.Fatalf("uncloaked model %q not found in response", modelID)
}

func TestRewriteClaudeDDModelInBody(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantModel string
	}{
		{
			name:      "encoded model is decoded",
			body:      `{"model":"claude-fable-5-dd-o4-tpg","messages":[]}`,
			wantModel: "gpt-4o",
		},
		{
			name:      "plain claude model unchanged",
			body:      `{"model":"claude-sonnet-4-6","messages":[]}`,
			wantModel: "claude-sonnet-4-6",
		},
		{
			name:      "encoded model with thinking suffix",
			body:      `{"model":"claude-fable-5-dd-o4-tpg(high)","stream":true}`,
			wantModel: "gpt-4o(high)",
		},
		{
			name:      "missing model field unchanged",
			body:      `{"messages":[]}`,
			wantModel: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rewriteClaudeDDModelInBody([]byte(tt.body))
			if model := gjson.GetBytes(got, "model").String(); model != tt.wantModel {
				t.Fatalf("model = %q, want %q; body=%s", model, tt.wantModel, string(got))
			}
		})
	}
}

func TestOfficialClaudeShortModelList(t *testing.T) {
	const short = "claude-test-short"
	const dated = short + "-20251001"
	const orphan = "claude-test-no-alias-20251001"
	const lifecycle = "test-short-list"
	reg := registry.GetGlobalRegistry()
	var records []*registry.ModelInfo
	for _, ids := range [][2]string{{short, dated}, {dated, dated}, {orphan, orphan}} {
		wire, err := json.Marshal(gin.H{"id": ids[1], "lifecycle": lifecycle, "created_at": "2025-10-01"})
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, &registry.ModelInfo{ID: ids[0], Type: "claude", OfficialClaudeModel: wire})
	}
	reg.RegisterClient(lifecycle, "claude", records)
	t.Cleanup(func() { reg.UnregisterClient(lifecycle) })
	for _, tt := range []struct {
		query  string
		prefer bool
		want   []string
	}{
		{"", true, []string{orphan, short}},
		{"&after_id=" + orphan, true, []string{short}},
		{"&before_id=" + short, true, []string{orphan}},
		{"&before_id=" + dated, true, []string{orphan}},
		{"&include_aliases=true", true, []string{orphan, short, dated}},
		{"", false, []string{orphan, dated}},
	} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest("GET", "/v1/models?lifecycle[]="+lifecycle+tt.query, nil)
		handler := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{Cfg: &sdkconfig.SDKConfig{ClaudeCode: sdkconfig.ClaudeCodeConfig{NativeAPICompatibility: true, OfficialModelDiscovery: true, PreferShortModelIDs: tt.prefer}}})
		handler.ClaudeModels(ctx)
		body := rec.Body.String()
		var ids []string
		for _, row := range gjson.Get(body, "data").Array() {
			ids = append(ids, row.Get("id").String())
		}
		if rec.Code != 200 || !slices.Equal(ids, tt.want) || gjson.Get(body, "first_id").String() != tt.want[0] || gjson.Get(body, "last_id").String() != tt.want[len(tt.want)-1] {
			t.Fatalf("prefer %v, query %q: %d %s", tt.prefer, tt.query, rec.Code, body)
		}
	}
}

func TestNativeClaudeModelProjectsConfiguredAlias(t *testing.T) {
	reg := registry.GetGlobalRegistry()
	const alias = "configured-sonnet"
	reg.RegisterClient("native-claude-api-key-test", "claude", []*registry.ModelInfo{{ID: alias, OwnedBy: "anthropic", DisplayName: "My Sonnet", Type: "claude", Created: 17}})
	t.Cleanup(func() { reg.UnregisterClient("native-claude-api-key-test") })
	h := NewClaudeCodeAPIHandler(&handlers.BaseAPIHandler{Cfg: &sdkconfig.SDKConfig{ClaudeCode: sdkconfig.ClaudeCodeConfig{NativeAPICompatibility: true, OfficialModelDiscovery: true}}})
	for _, detail := range []bool{false, true} {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest("GET", "/v1/models", nil)
		var model gjson.Result
		if detail {
			ctx.Params = gin.Params{{Key: "model", Value: alias}}
			h.ClaudeModel(ctx)
			model = gjson.Parse(rec.Body.String())
		} else {
			h.ClaudeModels(ctx)
			for _, entry := range gjson.Get(rec.Body.String(), "data").Array() {
				if entry.Get("id").String() == alias {
					model = entry
				}
			}
		}
		if rec.Code != 200 || model.Get("id").String() != alias || model.Get("display_name").String() != "My Sonnet" || model.Get("type").String() != "model" || model.Get("owned_by").Exists() {
			t.Fatalf("detail=%t status=%d model=%s", detail, rec.Code, model.Raw)
		}
	}
}
