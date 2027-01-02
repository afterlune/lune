package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func (a *Agent) ensureToolAdditions(ctx context.Context, state *State, permissionMode string) {
	if state == nil || a.categorized == nil || len(state.SelectedCategories) == 0 {
		return
	}
	// After a history rewrite inspect the actual window and restore
	// missing ones before the retained user turn, never inside a tool batch.
	insert := len(state.History.Items)
	if state.LastRequest.Compacted {
		for i, item := range state.History.Items {
			if msg, ok := item.(model.InputMessage); ok && msg.Role == model.RoleUser {
				insert = i
				break
			}
		}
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
		state.prefix.Context.Count = min(state.prefix.Context.Count, insert)
		state.History.Items = slices.Insert(state.History.Items, insert, model.InputItem(model.InputAdditionalTools{
			ID: id, Role: model.RoleDeveloper, Tools: definitions,
		}))
		insert++
		existing[id] = struct{}{}
		for _, name := range toolNames(definitions) {
			declared[name] = struct{}{}
		}
	}
}

// recordToolSelection stores the requested subset and reports what the next
// request will reveal. An empty list keeps the whole category available; a
// non-empty list that matches nothing keeps the category restricted instead of
// falling back to every tool in it.
func (a *Agent) recordToolSelection(state *State, category string, requested, names []string) string {
	if len(requested) == 0 {
		state.selectTools(category, nil)
		return "Category selected. Its tools will be available in the next request."
	}
	known := make([]string, 0, len(requested))
	var unknown []string
	for _, name := range requested {
		found := false
		for _, resolved := range a.resolveToolNames(category, name) {
			if contains(names, resolved) {
				found = true
				if !contains(known, resolved) {
					known = append(known, resolved)
				}
			}
		}
		if !found {
			unknown = append(unknown, name)
		}
	}
	state.selectTools(category, known)
	if len(known) == 0 {
		return fmt.Sprintf("No requested tool exists in category %q. Available tools: %s. Unknown tools: %s.", category, strings.Join(names, ", "), strings.Join(unknown, ", "))
	}
	message := "Category selected. The next request reveals: " + strings.Join(known, ", ") + "."
	if len(unknown) != 0 {
		message += " Unknown tools in this category: " + strings.Join(unknown, ", ") + "."
	}
	return message
}

// Discovery is additive. nil selects the whole category; an empty non-nil
// subset means no requested name matched, not permission to expose them all.
func (s *State) selectTools(category string, subset []string) {
	current, restricted := s.SelectedTools[category]
	if !contains(s.SelectedCategories, category) {
		s.SelectedCategories = append(s.SelectedCategories, category)
	} else if !restricted {
		return
	}
	if subset == nil {
		delete(s.SelectedTools, category)
		return
	}
	if s.SelectedTools == nil {
		s.SelectedTools = make(map[string][]string)
	}
	for _, name := range subset {
		if !contains(current, name) {
			current = append(current, name)
		}
	}
	s.SelectedTools[category] = current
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
