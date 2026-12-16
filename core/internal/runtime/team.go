package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

// teamExecutor supplies profile-specific requesters to branches in the agent
// graph. Branch state, scheduling, joins and recovery belong to luneGraph.
type teamExecutor struct {
	pinned    agentgraph.SubagentModel
	core      *Core
	models    *model.ProviderCatalog
	tools     *tool.Registry
	scheduler SubagentScheduler
}

func (t *teamExecutor) Profiles() map[string]model.ModelProfile {
	if t.pinned.Profile != "" {
		profile, ok := t.models.Profile(t.pinned.Profile)
		if !ok {
			return nil
		}
		return map[string]model.ModelProfile{t.pinned.Profile: profile}
	}
	return t.models.Profiles()
}

func (t *teamExecutor) MaxParallelAgents() int {
	limit := t.models.ParallelLimit()
	if t.scheduler != nil {
		if override := t.scheduler.MaxParallelAgents(limit); override > 0 {
			return override
		}
	}
	return limit
}

func branchSessionID(ctx context.Context, runID string) string {
	if id := publictool.CallIdentityFromContext(ctx).SessionID; id != "" {
		return id
	}
	return strings.TrimPrefix(runID, "lune-session-")
}

func (t *teamExecutor) PrepareBranch(ctx context.Context, state agentgraph.State, assignment agentgraph.TeamAssignment, _ agentgraph.TaskOptions) (agentgraph.State, error) {
	selectedProfile := assignment.Model
	if t.scheduler != nil {
		parentAgentID := ""
		if prefix, ok := strings.CutSuffix(state.AgentID, "/"+assignment.ID); ok {
			parentAgentID = prefix
		}
		permissionMode := state.PermissionOverride
		if permissionMode == "" && t.core != nil {
			permissionMode = string(t.core.PermissionMode())
		}
		plan, err := t.scheduler.Schedule(ctx, SubagentAssignment{
			SessionID:      branchSessionID(ctx, state.RunID),
			RunID:          state.RunID,
			ExecutionID:    state.ExecutionID,
			ParentAgentID:  parentAgentID,
			AgentID:        state.AgentID,
			TeamDispatchID: state.TeamRunID,
			ID:             assignment.ID,
			RequestedModel: assignment.Model,
			Task:           assignment.Task,
			DispatchMode:   state.TeamDispatchMode,
			Depth:          state.TeamDepth,
			MaxDepth:       state.Execution.MaxTeamDepth,
			PermissionMode: permissionMode,
			PlanMode:       state.PlanMode,
		})
		if err != nil {
			return agentgraph.State{}, err
		}
		if plan.ModelProfile != "" {
			selectedProfile = plan.ModelProfile
		}
		if plan.MaxToolRounds > 0 {
			state.MaxToolRounds = plan.MaxToolRounds
		}
		if plan.ReasoningEffort != "" {
			state.ReasoningEffort = plan.ReasoningEffort
		}
		if plan.PersonalInstructions != "" {
			state.PersonalInstructions = plan.PersonalInstructions
		}
		if len(plan.SelectedCategories) > 0 {
			state.SelectedCategories = append([]string(nil), plan.SelectedCategories...)
		}
		if plan.PermissionMode != "" {
			state.PermissionOverride = plan.PermissionMode
		}
		if plan.PlanMode != nil {
			state.PlanMode = *plan.PlanMode
		}
		if len(plan.AllowedTools) > 0 {
			trimmed := make([]string, 0, len(plan.AllowedTools))
			for _, name := range plan.AllowedTools {
				if clean := strings.TrimSpace(name); clean != "" {
					trimmed = append(trimmed, clean)
				}
			}
			if len(trimmed) == 0 {
				return agentgraph.State{}, fmt.Errorf("subagent %q allowed tools contained only blank entries", assignment.ID)
			}
			state.AllowedTools = trimmed
		}
	}

	if t.pinned.Profile != "" {
		if selectedProfile != t.pinned.Profile {
			return agentgraph.State{}, fmt.Errorf("subagent must use Orchestrator profile %q", t.pinned.Profile)
		}
		state.ReasoningEffort = t.pinned.Effort
	}
	profile, ok := t.models.Profile(selectedProfile)
	if !ok {
		return agentgraph.State{}, fmt.Errorf("team model profile %q is no longer configured", selectedProfile)
	}
	provider, ok := t.models.ProviderConfig(profile.Provider)
	if !ok {
		return agentgraph.State{}, fmt.Errorf("team provider %q is no longer configured", profile.Provider)
	}
	state.ModelProfile = selectedProfile
	if profile.ContextWindow > 0 {
		state.ContextWindow = profile.ContextWindow
	}
	if t.pinned.Profile != "" {
		state.ReserveOutputTokens = t.pinned.ReserveOutputTokens
		state.AutoCompact = t.pinned.AutoCompact
		state.AutoCompactThreshold = t.pinned.AutoCompactThreshold
		if t.pinned.ContextWindow > 0 {
			state.ContextWindow = t.pinned.ContextWindow
		}
	}
	state.Provider, state.Protocol = profile.Provider, provider.Protocol
	state.ServerCompaction, state.SupportsInputAudio = provider.ServerCompaction, profile.SupportsInputAudio
	state.Model, state.TeamModel, state.TeamProvider = profile.Model, profile.Model, profile.Provider
	return state, nil
}

func (t *teamExecutor) Requester(ctx context.Context, state agentgraph.State) (agentgraph.Requester, error) {
	profile, ok := t.models.Profile(state.ModelProfile)
	if !ok {
		return nil, fmt.Errorf("team model profile %q is no longer configured", state.ModelProfile)
	}
	provider, ok := t.models.ProviderConfig(profile.Provider)
	if !ok {
		return nil, fmt.Errorf("team provider %q is no longer configured", profile.Provider)
	}
	expectedWindow := profile.ContextWindow
	if state.Subagent.Profile != "" && state.Subagent.ContextWindow > 0 {
		expectedWindow = state.Subagent.ContextWindow
	}
	contextWindowChanged := expectedWindow > 0 && state.ContextWindow != expectedWindow
	if state.Provider != profile.Provider || state.Model != profile.Model || state.Protocol != provider.Protocol || state.ServerCompaction != provider.ServerCompaction || state.SupportsInputAudio != profile.SupportsInputAudio || contextWindowChanged {
		return nil, errors.New("team model configuration changed; the paused task remains pinned to its original profile")
	}

	var client *model.Client
	if resolver, ok := t.scheduler.(SubagentProviderResolver); ok {
		customProvider, err := resolver.ResolveProvider(ctx, SubagentBranchInfo{
			SessionID:    branchSessionID(ctx, state.RunID),
			RunID:        state.RunID,
			ExecutionID:  state.ExecutionID,
			AgentID:      state.AgentID,
			TeamRunID:    state.TeamRunID,
			TeamTaskID:   state.TeamTaskID,
			ModelProfile: state.ModelProfile,
			Provider:     state.Provider,
			Model:        state.Model,
			Depth:        state.TeamDepth,
		})
		if err != nil {
			return nil, err
		}
		if customProvider != nil {
			client, err = t.models.NewClientWithProvider(state.ModelProfile, customProvider, t.tools, t.core.logger)
			if err != nil {
				return nil, err
			}
		}
	}
	if client == nil {
		var err error
		client, err = t.models.NewClient(state.ModelProfile, t.tools, t.core.logger)
		if err != nil {
			return nil, err
		}
	}
	requester := agentruntime.NewUsageTrackingRequester(client, state.AgentID, state.ModelProfile, state.Provider, state.Model)
	requester.SetMaxOutputTokens(profile.MaxOutputTokens)
	requester.SetContextAgentUsageObserver(t.core.onAgentUsageContext)
	return requester, nil
}

func (t *teamExecutor) DispatchAsync(ctx context.Context, parent agentgraph.State, dispatch agentgraph.PendingSubagentDispatch, branches []agentgraph.State) (bool, error) {
	if t.scheduler == nil {
		return false, nil
	}
	dispatcher, ok := t.scheduler.(AsyncSubagentDispatcher)
	if !ok {
		return false, nil
	}
	tasks := make([]SubagentDispatchTask, len(branches))
	for i, branch := range branches {
		tasks[i] = SubagentDispatchTask{
			ID:                   branch.TeamTaskID,
			AgentID:              branch.AgentID,
			ModelProfile:         branch.ModelProfile,
			Provider:             branch.Provider,
			Model:                branch.Model,
			Task:                 branch.TeamTask,
			DispatchMode:         branch.TeamDispatchMode,
			MaxToolRounds:        branch.MaxToolRounds,
			ReasoningEffort:      branch.ReasoningEffort,
			PersonalInstructions: branch.PersonalInstructions,
			PermissionMode:       branch.PermissionOverride,
			PlanMode:             branch.PlanMode,
			AllowedTools:         append([]string(nil), branch.AllowedTools...),
		}
	}
	return dispatcher.Dispatch(ctx, SubagentDispatchRequest{
		SessionID:        branchSessionID(ctx, parent.RunID),
		RunID:            parent.RunID,
		ExecutionID:      parent.ExecutionID,
		DispatchID:       dispatch.DispatchID,
		CallID:           dispatch.CallID,
		ParentAgentID:    dispatch.ParentAgentID,
		DispatchMode:     dispatch.DispatchMode,
		MinimumSuccesses: dispatch.MinimumSuccesses,
		Depth:            dispatch.Depth,
		MaxDepth:         dispatch.MaxDepth,
		PermissionMode:   dispatch.PermissionMode,
		PlanMode:         dispatch.PlanMode,
		Tasks:            tasks,
	})
}
