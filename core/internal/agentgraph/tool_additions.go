package agentgraph

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/afterlune/lune/core/internal/model"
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
		definitions := model.DeferredDefinitions(a.tools, a.categorized.DefinitionsForCategory(category))
		definitions = a.visibleDefinitions(ctx, *state, definitions, permissionMode, state.PlanMode)
		if subset, restricted := state.SelectedTools[category]; restricted {
			definitions = filterDefinitions(definitions, subset)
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
			if matches := matchToolNames(available, name); len(matches) > 0 {
				kept = append(kept, matches[0])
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
	definitions := a.visibleDefinitions(ctx, *state, model.DeferredDefinitions(a.tools, a.categorized.DefinitionsForCategory(category)), permissionMode, state.PlanMode)
	names := toolNames(definitions)
	known := make([]string, 0, len(requested))
	unknown := make([]string, 0)
	for _, name := range requested {
		matches := matchToolNames(names, name)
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

// matchToolNames resolves a requested name against the declared tools. MCP
// tools are exposed as mcp__<server>__<name>_<hash>, so a bare or prefixed name
// must still find its definition.
func matchToolNames(names []string, requested string) []string {
	short := requested
	if index := strings.LastIndex(short, "__"); index >= 0 {
		short = short[index+2:]
	}
	short = trimToolSuffix(short)
	var matches []string
	for _, name := range names {
		candidate := name
		if index := strings.LastIndex(candidate, "__"); index >= 0 {
			candidate = candidate[index+2:]
		}
		candidate = trimToolSuffix(candidate)
		if name == requested || candidate == short {
			matches = append(matches, name)
		}
	}
	return matches
}

// trimToolSuffix drops the trailing _<hex> that keeps MCP tool names unique.
func trimToolSuffix(name string) string {
	index := strings.LastIndex(name, "_")
	if index <= 0 {
		return name
	}
	suffix := name[index+1:]
	if len(suffix) == 0 || len(suffix) > 16 {
		return name
	}
	for _, char := range suffix {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return name
		}
	}
	return name[:index]
}

// filterDefinitions keeps only the named tools, preserving declaration order.
func filterDefinitions(definitions []model.ResponseTool, names []string) []model.ResponseTool {
	filtered := make([]model.ResponseTool, 0, len(definitions))
	for _, definition := range definitions {
		function, ok := definition.(model.FunctionTool)
		if !ok {
			continue
		}
		for _, name := range names {
			if len(matchToolNames([]string{function.Name}, name)) > 0 {
				filtered = append(filtered, definition)
				break
			}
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
