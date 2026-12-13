package agentgraph

import (
	"context"
	"fmt"

	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

type toolAvailabilityChecker interface {
	ToolAvailability(ctx context.Context, name, mode string, planMode bool) runtimepermission.ToolAvailabilityStatus
}

func (a *Agent) toolContextForState(ctx context.Context, state State) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if state.RunID != "" {
		identity.RunID = state.RunID
	}
	if state.ExecutionID != "" {
		identity.ExecutionID = state.ExecutionID
	}
	if state.AgentID != "" {
		identity.AgentID = state.AgentID
		ctx = model.WithAgentID(ctx, state.AgentID)
	}
	return publictool.WithCallIdentity(ctx, identity)
}

func (a *Agent) toolAvailability(ctx context.Context, state State, permissionMode string, planMode bool, name string) runtimepermission.ToolAvailabilityStatus {
	if permissionMode == "" {
		permissionMode = a.permissionMode(state)
	}
	toolCtx := a.toolContextForState(ctx, state)
	if checker, ok := a.tools.(toolAvailabilityChecker); ok {
		status := checker.ToolAvailability(toolCtx, name, permissionMode, planMode)
		if status != runtimepermission.ToolAvailable {
			return status
		}
		if a.options.ToolVisibleForMode != nil {
			if !a.options.ToolVisibleForMode(name, permissionMode) {
				return runtimepermission.ToolDeniedByPermissionMode
			}
		} else if a.options.ToolVisible != nil && !a.options.ToolVisible(name) {
			return runtimepermission.ToolDeniedByPermissionMode
		}
		if planMode && a.options.ToolReadOnly != nil && !a.options.ToolReadOnly(name) {
			return runtimepermission.ToolDeniedByPlanMode
		}
		if len(state.AllowedTools) > 0 && !contains(state.AllowedTools, name) {
			return runtimepermission.ToolDeniedByPermissionMode
		}
		return runtimepermission.ToolAvailable
	}
	metadata, exists := a.tools.ToolMetadata(name)
	if !exists {
		return runtimepermission.ToolNotFound
	}
	isVisible := true
	if a.options.ToolVisibleForMode != nil {
		isVisible = a.options.ToolVisibleForMode(name, permissionMode)
	} else if a.options.ToolVisible != nil {
		isVisible = a.options.ToolVisible(name)
	}
	if !isVisible {
		return runtimepermission.ToolDeniedByPermissionMode
	}
	if planMode {
		readOnly := metadata.ReadOnly
		if a.options.ToolReadOnly != nil {
			readOnly = a.options.ToolReadOnly(name)
		}
		if !readOnly {
			return runtimepermission.ToolDeniedByPlanMode
		}
	}
	if len(state.AllowedTools) > 0 && !contains(state.AllowedTools, name) {
		return runtimepermission.ToolDeniedByPermissionMode
	}
	return runtimepermission.ToolAvailable
}

func (a *Agent) visibleTools(ctx context.Context, state State, permissionMode string) ([]model.ResponseTool, []string, error) {
	visible, _, names, err := a.computeRequestTools(ctx, state, permissionMode, false)
	return visible, names, err
}

func (a *Agent) requestTools(ctx context.Context, state State, permissionMode string, appendOnly bool) ([]model.ResponseTool, []string, error) {
	visible, topLevel, names, err := a.computeRequestTools(ctx, state, permissionMode, appendOnly)
	if err != nil {
		return nil, nil, err
	}
	if appendOnly && len(a.currentCategories()) > 0 {
		return topLevel, names, nil
	}
	return visible, names, nil
}

func (a *Agent) computeRequestTools(ctx context.Context, state State, permissionMode string, appendOnly bool) ([]model.ResponseTool, []model.ResponseTool, []string, error) {
	if permissionMode == "" {
		permissionMode = a.permissionMode(state)
	}
	addRuntimeTools := func(definitions []model.ResponseTool) []model.ResponseTool {
		canDelegate := state.TeamDepth < state.Execution.MaxTeamDepth && state.Execution.MaxTeamChildrenPerAgent > 0
		if a.options.Team != nil && len(a.options.Team.Profiles()) > 0 && canDelegate {
			definitions = append(definitions, teamDispatchDefinition(a.options.Team))
		}
		if a.options.AskUser && !state.NoInteractiveDecisions && !state.TeamBranch {
			definitions = append(definitions, askUserDefinition())
		}
		return definitions
	}
	if len(a.currentCategories()) == 0 {
		definitions := a.visibleDefinitions(ctx, state, a.tools.Definitions(), permissionMode, state.PlanMode)
		definitions = addRuntimeTools(definitions)
		return definitions, definitions, toolNames(definitions), nil
	}
	categories, categoryDefs := a.visibleCategoriesWithDefs(ctx, state, permissionMode, state.PlanMode)
	always := a.visibleDefinitions(ctx, state, model.AlwaysVisibleDefinitions(a.tools), permissionMode, state.PlanMode)
	if len(categories) > 0 {
		selector, err := model.CategorySelectorDefinition(categories)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("build category selector: %w", err)
		}
		always = append(always, selector)
	}
	var topLevel []model.ResponseTool
	if appendOnly {
		topLevel = addRuntimeTools(append([]model.ResponseTool(nil), always...))
	}
	definitions := append([]model.ResponseTool(nil), always...)
	selectedCategories := state.SelectedCategories
	for _, cat := range categories {
		if !contains(selectedCategories, cat.Name) {
			continue
		}
		defs, ok := categoryDefs[cat.Name]
		if !ok {
			continue
		}
		// A provider that keeps tool declarations in the top-level list still
		// honours the requested subset, so on-demand loading is not GPT-only.
		if subset, restricted := state.SelectedTools[cat.Name]; restricted {
			defs = filterDefinitions(defs, subset)
		}
		definitions = append(definitions, defs...)
	}
	definitions = addRuntimeTools(definitions)
	return definitions, topLevel, toolNames(definitions), nil
}

func (a *Agent) currentCategories() []model.ToolCategory {
	if a.categorized == nil {
		return nil
	}
	return a.categorized.Categories()
}

func (a *Agent) visibleCategories(ctx context.Context, state State, permissionMode string, planMode bool) []model.ToolCategory {
	categories, _ := a.visibleCategoriesWithDefs(ctx, state, permissionMode, planMode)
	return categories
}

func (a *Agent) visibleCategoriesWithDefs(ctx context.Context, state State, permissionMode string, planMode bool) ([]model.ToolCategory, map[string][]model.ResponseTool) {
	allCategories := a.currentCategories()
	var categories []model.ToolCategory
	categoryDefs := make(map[string][]model.ResponseTool, len(allCategories))
	for _, category := range allCategories {
		deferred := model.DeferredDefinitions(a.tools, a.categorized.DefinitionsForCategory(category.Name))
		defs := a.visibleDefinitions(ctx, state, deferred, permissionMode, planMode)
		if len(defs) == 0 {
			continue
		}
		categories = append(categories, category)
		categoryDefs[category.Name] = defs
	}
	return categories, categoryDefs
}

func (a *Agent) visibleDefinitions(ctx context.Context, state State, definitions []model.ResponseTool, permissionMode string, planMode bool) []model.ResponseTool {
	visible := make([]model.ResponseTool, 0, len(definitions))
	for _, definition := range definitions {
		function, ok := definition.(model.FunctionTool)
		if !ok || a.toolAvailability(ctx, state, permissionMode, planMode, function.Name) == runtimepermission.ToolAvailable {
			visible = append(visible, definition)
		}
	}
	return visible
}

func (a *Agent) categoryForTool(name string) string {
	if a.categorized == nil {
		return ""
	}
	if a.tools != nil {
		if meta, ok := a.tools.ToolMetadata(name); ok && meta.Category.Name != "" {
			return meta.Category.Name
		}
	}
	for _, category := range a.currentCategories() {
		for _, definition := range a.categorized.DefinitionsForCategory(category.Name) {
			if function, ok := definition.(model.FunctionTool); ok && function.Name == name {
				return category.Name
			}
		}
	}
	return ""
}

func unavailableToolMessageForStatus(name string, status runtimepermission.ToolAvailabilityStatus, permissionMode, discoverableCategory string) string {
	switch status {
	case runtimepermission.ToolNotFound:
		return fmt.Sprintf("Tool %q does not exist and is not registered in a discoverable category.", name)
	case runtimepermission.ToolDeniedByPermissionMode:
		if permissionMode != "" {
			return fmt.Sprintf("Tool %q is disabled by the current permission mode (%s).", name, permissionMode)
		}
		return fmt.Sprintf("Tool %q is disabled by the current permission mode.", name)
	case runtimepermission.ToolDeniedByPlanMode:
		return fmt.Sprintf("Tool %q is disabled in Plan mode because it is not read-only.", name)
	case runtimepermission.ToolUnavailableAtRuntime:
		return fmt.Sprintf("Tool %q is currently unavailable in this execution context.", name)
	default:
		if discoverableCategory != "" {
			return fmt.Sprintf("Tool %q belongs to category %q, which is not visible in this request. Call %s with category %q, then retry the tool in the next request.",
				name, discoverableCategory, model.CategorySelectorName, discoverableCategory)
		}
		return fmt.Sprintf("Tool %q is not visible in this request.", name)
	}
}

func toolNames(definitions []model.ResponseTool) []string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		if function, ok := definition.(model.FunctionTool); ok {
			if !contains(names, function.Name) {
				names = append(names, function.Name)
			}
		}
	}
	return names
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func (a *Agent) permissionMode(state State) string {
	if state.PermissionOverride != "" {
		return state.PermissionOverride
	}
	if a.options.CurrentPermissionMode != nil {
		return a.options.CurrentPermissionMode()
	}
	return ""
}
