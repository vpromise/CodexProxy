package claude

import (
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

func (h *ClaudeCodeAPIHandler) ClaudeModel(c *gin.Context) {
	name := c.Param("model")
	for _, record := range h.ModelsForRequest(c, "claude", h.Models()) {
		if record["id"] != name || !isOfficialClaudeModel(record) {
			continue
		}
		if id, ok := record["canonical_id"].(string); ok {
			record["id"] = id
			delete(record, "canonical_id")
		}
		EnsureRequestID(c)
		c.JSON(http.StatusOK, record)
		return
	}
	WriteProtocolError(c, http.StatusNotFound, "model: "+name)
}

func isOfficialClaudeModel(record map[string]any) bool {
	id, _ := record["id"].(string)
	_, hasCapabilities := record["capabilities"]
	_, hasLifecycle := record["lifecycle"]
	return strings.HasPrefix(id, "claude-") && (hasCapabilities || hasLifecycle)
}

func (h *ClaudeCodeAPIHandler) officialClaudeModels(c *gin.Context) {
	EnsureRequestID(c)
	limit := 20
	if raw, ok := c.GetQuery("limit"); ok {
		n, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			WriteProtocolError(c, http.StatusBadRequest, "limit: Input should be a valid integer, unable to parse string as an integer")
			return
		case n < 1:
			WriteProtocolError(c, http.StatusBadRequest, "limit: Input should be greater than or equal to 1")
			return
		case n > 1000:
			WriteProtocolError(c, http.StatusBadRequest, "limit: Input should be less than or equal to 1000")
			return
		}
		limit = n
	}

	if _, exists := c.GetQuery("lifecycle"); exists {
		WriteProtocolError(c, http.StatusBadRequest, "the parameter name is `lifecycle[]`")
		return
	}
	lifecycles := c.QueryArray("lifecycle[]")
	includeAliases := c.Query("include_aliases") == "true"
	models := make([]map[string]any, 0)
	for _, model := range h.ModelsForRequest(c, "claude", h.Models()) {
		if !isOfficialClaudeModel(model) {
			continue
		}
		if len(lifecycles) > 0 {
			lifecycle, _ := model["lifecycle"].(string)
			if !slices.Contains(lifecycles, lifecycle) {
				continue
			}
		}
		models = append(models, model)
	}
	shortIDs := make(map[string]string)
	if !includeAliases {
		if h.Cfg.ClaudeCode.PreferShortModelIDs {
			for _, model := range models {
				id := model["id"].(string)
				canonical, _ := model["canonical_id"].(string)
				date, ok := strings.CutPrefix(canonical, id+"-")
				if ok && len(date) == 8 && strings.Trim(date, "0123456789") == "" {
					shortIDs[canonical] = id
				}
			}
		}
		visible := models[:0]
		for _, model := range models {
			id := model["id"].(string)
			if canonical, ok := model["canonical_id"].(string); ok {
				if shortIDs[canonical] != id {
					continue
				}
				model = maps.Clone(model)
				delete(model, "canonical_id")
			} else if _, covered := shortIDs[id]; covered {
				continue
			}
			visible = append(visible, model)
		}
		models = visible
	}
	sort.SliceStable(models, func(i, j int) bool {
		a, _ := models[i]["created_at"].(string)
		b, _ := models[j]["created_at"].(string)
		if a != b {
			return a > b
		}
		return models[i]["id"].(string) < models[j]["id"].(string)
	})
	after, before := c.Query("after_id"), c.Query("before_id")
	if after != "" && before != "" {
		WriteProtocolError(c, http.StatusBadRequest, "cannot specify both `before_id` and `after_id`")
		return
	}
	cursor := after
	if cursor == "" {
		cursor = before
	}
	if cursor != "" {
		if short, ok := shortIDs[cursor]; ok {
			cursor = short
		}
		offset := -1
		for i, model := range models {
			if model["id"] == cursor {
				offset = i
				break
			}
		}
		if offset < 0 {
			WriteProtocolError(c, http.StatusBadRequest, "Model with id "+cursor+" not found")
			return
		}
		if after != "" {
			models = models[offset+1:]
		} else {
			models = models[:offset]
		}
	}
	hasMore := len(models) > limit
	if hasMore {
		if before != "" && after == "" {
			models = models[len(models)-limit:]
		} else {
			models = models[:limit]
		}
	}
	var first, last any
	if len(models) != 0 {
		first, last = models[0]["id"], models[len(models)-1]["id"]
	}
	c.JSON(http.StatusOK, gin.H{"data": models, "has_more": hasMore, "first_id": first, "last_id": last})
}
