package agentgraph

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/afterlune/lune/core/internal/model"
)

func (a *Agent) ensureToolAdditions(state *State, permissionMode string) {
	if state == nil || a.categorized == nil || len(state.SelectedCategories) == 0 {
		return
	}
	existing := make(map[string]struct{})
	for _, item := range state.History.Items {
		switch item := item.(type) {
		case model.InputAdditionalTools:
			existing[item.ID] = struct{}{}
		case *model.InputAdditionalTools:
			if item != nil {
				existing[item.ID] = struct{}{}
			}
		}
	}
	for _, category := range state.SelectedCategories {
		definitions := model.DeferredDefinitions(a.tools, a.categorized.DefinitionsForCategory(category))
		definitions = a.visibleDefinitions(definitions, permissionMode, state.PlanMode)
		if len(definitions) == 0 {
			continue
		}
		id := toolAdditionID(category, definitions)
		if _, ok := existing[id]; ok {
			continue
		}
		state.History.Items = append(state.History.Items, model.InputAdditionalTools{
			ID: id, Role: model.RoleDeveloper, Tools: definitions,
		})
		existing[id] = struct{}{}
	}
}

func toolAdditionID(category string, definitions []model.ResponseTool) string {
	encoded, _ := json.Marshal(definitions)
	digest := sha256.Sum256(append([]byte(category+"\x00"), encoded...))
	return "at_" + hex.EncodeToString(digest[:12])
}

func allowedToolsChoice(names []string) *model.ToolChoice {
	tools := make([]model.NamedToolChoice, 0, len(names))
	for _, name := range names {
		if name != "" {
			tools = append(tools, model.NamedToolChoice{Name: name})
		}
	}
	if len(tools) == 0 {
		return nil
	}
	return &model.ToolChoice{Allowed: &model.AllowedToolsChoice{Mode: "auto", Tools: tools}}
}
