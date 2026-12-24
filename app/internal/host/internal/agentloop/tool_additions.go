package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/model"
)

func (a *Agent) ensureToolAdditions(ctx context.Context, state *State, permissionMode string) {
	if state == nil || a.categorized == nil || len(state.SelectedCategories) == 0 {
		return
	}
	existing := make(map[string]struct{})
	declared := make(map[string]struct{})
	for _, item := range state.History.Items {
		addition, valid := replayedToolAddition(item)
		if !valid || addition == nil {
			continue
		}
		existing[addition.ID] = struct{}{}
		for _, name := range toolNames(addition.Tools) {
			declared[name] = struct{}{}
		}
	}
	for _, category := range state.SelectedCategories {
		definitions := modelruntime.DeferredDefinitions(a.catalog, a.categorized.DefinitionsForCategory(category))
		definitions = a.visibleDefinitions(ctx, *state, definitions, permissionMode)
		if subset, restricted := state.SelectedTools[category]; restricted {
			definitions = a.filterDefinitions(category, definitions, subset)
		}
		definitions = withoutDefinitions(definitions, declared)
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
		for _, name := range toolNames(definitions) {
			declared[name] = struct{}{}
		}
	}
}

// restoreSelectedTools keeps the previous task's tool subset so the declaration
// list does not grow back to the whole category between tasks, which would
// invalidate the provider's cached prefix.
func (a *Agent) restoreSelectedTools(state *State, selected map[string][]string) {
	if state == nil || len(selected) == 0 || a.categorized == nil {
		return
	}
	for category, names := range selected {
		available := toolNames(a.categorized.DefinitionsForCategory(category))
		kept := make([]string, 0, len(names))
		for _, name := range names {
			for _, match := range a.resolveToolNames(category, name) {
				if contains(available, match) {
					kept = append(kept, match)
					break
				}
			}
		}
		if len(kept) == 0 {
			// Every remembered tool disappeared from the registry, so fall back
			// to the whole category instead of revealing nothing.
			continue
		}
		if state.SelectedTools == nil {
			state.SelectedTools = make(map[string][]string)
		}
		state.SelectedTools[category] = kept
	}
}

// recordToolSelection stores the requested subset and reports what the next
// request will reveal. An empty list keeps the whole category available; a
// non-empty list that matches nothing keeps the category restricted instead of
// falling back to every tool in it.
func (a *Agent) recordToolSelection(ctx context.Context, state *State, permissionMode, category string, requested []string) string {
	if len(requested) == 0 {
		delete(state.SelectedTools, category)
		return "Category selected. Its tools will be available in the next request."
	}
	definitions := a.visibleDefinitions(ctx, *state, modelruntime.DeferredDefinitions(a.catalog, a.categorized.DefinitionsForCategory(category)), permissionMode)
	names := toolNames(definitions)
	known := make([]string, 0, len(requested))
	unknown := make([]string, 0)
	for _, name := range requested {
		var matches []string
		for _, match := range a.resolveToolNames(category, name) {
			if contains(names, match) {
				matches = append(matches, match)
			}
		}
		if len(matches) == 0 {
			unknown = append(unknown, name)
			continue
		}
		known = append(known, matches...)
	}
	if len(known) == 0 {
		// The model named tools this category does not expose. Keep the
		// restriction so the next request stays small and return the real
		// names so it can retry.
		if state.SelectedTools == nil {
			state.SelectedTools = make(map[string][]string)
		}
		if _, ok := state.SelectedTools[category]; !ok {
			state.SelectedTools[category] = nil
		}
		message := fmt.Sprintf("No requested tool exists in category %q. Available tools: %s.", category, strings.Join(names, ", "))
		if len(unknown) > 0 {
			message += " Unknown tools: " + strings.Join(unknown, ", ") + "."
		}
		return message
	}
	for _, name := range known {
		rememberSelectedTool(state, category, name)
	}
	message := "Category selected. The next request reveals: " + strings.Join(known, ", ") + "."
	if len(unknown) > 0 {
		message += " Unknown tools in this category: " + strings.Join(unknown, ", ") + "."
	}
	return message
}

func rememberSelectedTool(state *State, category, name string) {
	if name == "" {
		return
	}
	if state.SelectedTools == nil {
		state.SelectedTools = make(map[string][]string)
	}
	if contains(state.SelectedTools[category], name) {
		return
	}
	state.SelectedTools[category] = append(state.SelectedTools[category], name)
}

type toolNameResolver interface {
	ResolveToolNames(category, requested string) []string
}

// resolveToolNames accepts exact registered names and aliases declared by the
// tool owner for the requested category.
func (a *Agent) resolveToolNames(category, requested string) []string {
	if resolver, ok := a.catalog.(toolNameResolver); ok {
		return resolver.ResolveToolNames(category, requested)
	}
	if meta, ok := a.catalog.ToolMetadata(requested); ok && meta.Category.Name == category {
		return []string{requested}
	}
	return nil
}

// filterDefinitions keeps only the named or declared-alias tools, preserving
// declaration order.
func (a *Agent) filterDefinitions(category string, definitions []model.ResponseTool, names []string) []model.ResponseTool {
	filtered := make([]model.ResponseTool, 0, len(definitions))
	allowed := make(map[string]struct{})
	for _, name := range names {
		for _, resolved := range a.resolveToolNames(category, name) {
			allowed[resolved] = struct{}{}
		}
	}
	for _, definition := range definitions {
		function, ok := definition.(model.FunctionTool)
		if !ok {
			continue
		}
		if _, ok := allowed[function.Name]; ok {
			filtered = append(filtered, definition)
		}
	}
	return filtered
}

// withoutDefinitions drops tools whose schema already appears in history so a
// later selection never declares the same tool twice.
func withoutDefinitions(definitions []model.ResponseTool, declared map[string]struct{}) []model.ResponseTool {
	if len(declared) == 0 {
		return definitions
	}
	filtered := make([]model.ResponseTool, 0, len(definitions))
	for _, definition := range definitions {
		function, ok := definition.(model.FunctionTool)
		if !ok {
			continue
		}
		if _, ok := declared[function.Name]; ok {
			continue
		}
		filtered = append(filtered, definition)
	}
	return filtered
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
		mode := "none"
		return &model.ToolChoice{Mode: &mode}
	}
	return &model.ToolChoice{Allowed: &model.AllowedToolsChoice{Mode: "auto", Tools: tools}}
}

func appendOnlyToolChoice(input *model.ResponseInput, visibleNames []string) *model.ToolChoice {
	if input != nil {
		for _, item := range input.Items {
			addition, valid := replayedToolAddition(item)
			if !valid {
				return allowedToolsChoice(visibleNames)
			}
			if addition == nil {
				continue
			}
			names := toolNames(addition.Tools)
			if len(names) != len(addition.Tools) {
				return allowedToolsChoice(visibleNames)
			}
			for _, name := range names {
				if !contains(visibleNames, name) {
					// Tools added earlier in history can still be visible to
					// the model after their category or permissions change.
					return allowedToolsChoice(visibleNames)
				}
			}
		}
	}
	if len(visibleNames) == 0 {
		return nil
	}
	mode := "auto"
	return &model.ToolChoice{Mode: &mode}
}

func replayedToolAddition(item model.InputItem) (*model.InputAdditionalTools, bool) {
	var raw json.RawMessage
	switch item := item.(type) {
	case model.InputAdditionalTools:
		return &item, true
	case *model.InputAdditionalTools:
		return item, true
	case model.UnknownInputItem:
		raw = item.Raw
	case *model.UnknownInputItem:
		if item != nil {
			raw = item.Raw
		}
	}
	if len(raw) == 0 {
		return nil, true
	}
	var header struct{ Type string }
	if json.Unmarshal(raw, &header) != nil {
		return nil, false
	}
	if header.Type != "additional_tools" {
		return nil, true
	}
	var addition model.InputAdditionalTools
	if json.Unmarshal(raw, &addition) != nil {
		return nil, false
	}
	return &addition, true
}
