package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type taskRunConfig struct {
	sessionID              string
	maxRounds              int
	modelOverride          string
	executionOptions       ExecutionOptions
	executionOverride      bool
	permissionOverride     string
	permissionLimit        string
	planMode               bool
	authorization          publictool.PlanAuthorization
	noInteractiveDecisions bool
	responseText           *publicmodel.ResponseText
	resume                 bool
	executionID            string
}

type taskRunSetup struct {
	config         *runtimeSnapshot
	saved          Session
	settings       SessionSettings
	profile        model.ModelProfile
	effectiveModel string
	taskOptions    agentgraph.TaskOptions
	transcript     *model.ResponseInput
	modelContext   *model.ResponseInput
	contextKey     string
}

func (c *Core) prepareTaskRun(ctx context.Context, request taskRunConfig) (taskRunSetup, error) {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return taskRunSetup{}, errors.New("core configuration snapshot is unavailable")
	}
	request.modelOverride = strings.TrimSpace(request.modelOverride)
	saved, err := c.getSession(ctx, request.sessionID)
	if err != nil {
		return taskRunSetup{}, err
	}
	settings := saved.Settings
	var pendingState agentgraph.State
	if request.resume {
		var ok bool
		pendingState, ok, err = c.pendingState(ctx, request.sessionID)
		if err != nil {
			return taskRunSetup{}, fmt.Errorf("inspect paused task settings: %w", err)
		}
		if !ok {
			return taskRunSetup{}, errors.New("no paused task exists in this session")
		}
		if pendingState.TaskSettingsVersion != agentgraph.CurrentTaskSettingsVersion {
			return taskRunSetup{}, checkpointSettingsVersionError(pendingState.TaskSettingsVersion)
		}
		if pendingState.ModelProfile != "" {
			settings.ModelProfile = pendingState.ModelProfile
		}
		settings.ReasoningEffort = pendingState.ReasoningEffort
		// Only the frozen task settings matter when resuming.
		settings.Orchestrator = OrchestratorSettings{}
		if sub := pendingState.Subagent; sub.Profile != "" {
			profile, ok := snap.models.Profile(sub.Profile)
			if !ok || profile.Model != sub.Model || profile.Provider != sub.Provider {
				return taskRunSetup{}, fmt.Errorf("paused subagent profile %q changed or is unavailable", sub.Profile)
			}
		}
	} else if o := settings.Orchestrator; o.Enabled {
		lead := o.Lead(request.planMode)
		settings.ModelProfile, settings.ReasoningEffort = lead.Profile, lead.Effort
		settings.FastMode = false
		if request.modelOverride != "" {
			return taskRunSetup{}, errors.New("model override conflicts with Orchestrator")
		}
	}
	profile, ok := snap.models.Profile(settings.ModelProfile)
	if !ok {
		return taskRunSetup{}, fmt.Errorf("session model profile %q is not configured", settings.ModelProfile)
	}
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return taskRunSetup{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	if request.resume && ((pendingState.Provider != "" && pendingState.Provider != profile.Provider) ||
		(pendingState.Model != "" && pendingState.Model != profile.Model)) {
		return taskRunSetup{}, fmt.Errorf("paused task model profile %q changed in config; it remains pinned to provider %q and model %q", settings.ModelProfile, pendingState.Provider, pendingState.Model)
	}
	if request.resume && pendingState.Protocol != "" && (pendingState.Protocol != providerConfig.Protocol || pendingState.ServerCompaction != providerConfig.ServerCompaction) {
		return taskRunSetup{}, fmt.Errorf("paused task provider protocol or compaction capability changed; it remains pinned to %q with serverCompaction=%t", pendingState.Protocol, pendingState.ServerCompaction)
	}
	if request.resume {
		settings, err = normalizeSessionModelSettingsWithCatalog(snap.models, settings)
	} else {
		settings, err = normalizeSessionSettingsWithSnapshot(snap, settings)
	}
	if err != nil {
		return taskRunSetup{}, err
	}
	profile, _ = snap.models.Profile(settings.ModelProfile)
	var taskOptions agentgraph.TaskOptions
	if request.resume {
		taskOptions = taskOptionsFromState(pendingState)
		if taskOptions.PermissionOverride == "" {
			switch {
			case request.permissionOverride != "":
				taskOptions.PermissionOverride = request.permissionOverride
			case settings.PermissionMode != "":
				taskOptions.PermissionOverride = settings.PermissionMode
			default:
				taskOptions.PermissionOverride = string(c.PermissionMode())
			}
		}
		if request.permissionLimit != "" {
			taskOptions.PermissionOverride = string(capPermissionMode(PermissionMode(taskOptions.PermissionOverride), PermissionMode(request.permissionLimit)))
		}
		if request.executionOverride {
			taskOptions.Execution = agentExecutionOptions(mergeTeamExecutionDefaults(snap.executionDefaults, request.executionOptions))
		}
		request.maxRounds = taskOptions.MaxToolRounds
	} else {
		budgetSettings := settings
		if o := settings.Orchestrator; o.Enabled {
			budgetSettings = roleBudgetSettings(settings, o.Lead(request.planMode))
		}
		effective, resolveErr := resolveTaskSettingsFromDefaults(snap.taskDefaults, budgetSettings)
		if resolveErr != nil {
			return taskRunSetup{}, resolveErr
		}
		if effective.ContextWindow <= 0 && profile.ContextWindow > 0 {
			effective.ContextWindow = profile.ContextWindow
			if effective.ReserveOutputTokens >= effective.ContextWindow {
				return taskRunSetup{}, fmt.Errorf("reserveOutputTokens must be smaller than model profile %q contextWindow", settings.ModelProfile)
			}
		}
		taskOptions = agentgraph.TaskOptions{
			MaxToolRounds: request.maxRounds, ReasoningEffort: settings.ReasoningEffort,
			FastMode: settings.FastMode,
			PlanMode: request.planMode,
			Model:    request.modelOverride, PersonalInstructions: snap.personalInstructions,
			Goal: effective.Goal, ContextWindow: effective.ContextWindow,
			ReserveOutputTokens: effective.ReserveOutputTokens, AutoCompact: effective.AutoCompact,
			AutoCompactThreshold:   effective.AutoCompactThreshold,
			LastInputTokens:        latestLeadInputTokens(saved.UsageRequests, profile.Provider, settings.ModelProfile),
			Execution:              agentExecutionOptions(mergeExecutionOptions(snap.executionDefaults, request.executionOptions)),
			PermissionOverride:     request.permissionOverride,
			PlanAuthorization:      request.authorization,
			NoInteractiveDecisions: request.noInteractiveDecisions,
			ResponseText:           clonePublicResponseText(request.responseText),
		}
	}
	if o := settings.Orchestrator; o.Enabled {
		sub, _ := snap.models.Profile(o.Subagent.Profile)
		subBudget, subErr := resolveTaskSettingsFromDefaults(snap.taskDefaults, roleBudgetSettings(settings, o.Subagent))
		if subErr != nil {
			return taskRunSetup{}, fmt.Errorf("Orchestrator subagent budget: %w", subErr)
		}
		if subBudget.ContextWindow <= 0 && sub.ContextWindow > 0 {
			subBudget.ContextWindow = sub.ContextWindow
			if subBudget.ReserveOutputTokens >= subBudget.ContextWindow {
				return taskRunSetup{}, fmt.Errorf("reserveOutputTokens must be smaller than model profile %q contextWindow", o.Subagent.Profile)
			}
		}
		taskOptions.Subagent = agentgraph.SubagentModel{
			Profile: o.Subagent.Profile, Effort: o.Subagent.Effort, Provider: sub.Provider, Model: sub.Model,
			ContextWindow: subBudget.ContextWindow, ReserveOutputTokens: subBudget.ReserveOutputTokens,
			AutoCompact: subBudget.AutoCompact, AutoCompactThreshold: subBudget.AutoCompactThreshold,
		}
	}
	if !request.resume && len(saved.AgentContext) > 0 {
		if err := json.Unmarshal(saved.AgentContext, &taskOptions.Conversation); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode agent context: %w", err)
		}
	}
	if request.resume {
		if taskOptions.ExecutionID == "" {
			return taskRunSetup{}, errors.New("paused task checkpoint is missing its execution identity; discard it and start a new task")
		}
		if request.executionID != "" && request.executionID != taskOptions.ExecutionID {
			return taskRunSetup{}, errors.New("queued recovery execution id does not match the paused checkpoint")
		}
	} else {
		if request.executionID != "" {
			taskOptions.ExecutionID = request.executionID
		} else {
			taskOptions.ExecutionID, err = newID()
			if err != nil {
				return taskRunSetup{}, fmt.Errorf("create task execution ID: %w", err)
			}
		}
	}
	if !request.resume {
		ref := c.goalRun(taskOptions.ExecutionID)
		if ref.ID != "" {
			goal, goalErr := c.sessions.Goal(ctx, request.sessionID)
			if goalErr != nil {
				return taskRunSetup{}, goalErr
			}
			if goal == nil || goal.ID != ref.ID || goal.Revision != ref.Revision {
				return taskRunSetup{}, errStaleGoal
			}
			taskOptions.Goal, taskOptions.GoalID, taskOptions.GoalRevision, taskOptions.AutomaticGoal = goalInstructions(goal), goal.ID, goal.Revision, ref.Automatic
		}
		instructions, instructionErr := c.initialProjectInstructionsForTask(ctx, request.sessionID, taskOptions.ExecutionID)
		if instructionErr != nil {
			return taskRunSetup{}, fmt.Errorf("load workspace AGENTS.md: %w", instructionErr)
		}
		taskOptions.ProjectInstructionsReady = true
		taskOptions.ProjectInstructions = instructions
	}
	var transcript *model.ResponseInput
	if len(saved.History) > 0 && string(saved.History) != "null" {
		var decoded model.ResponseInput
		if err := json.Unmarshal(saved.History, &decoded); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode session history: %w", err)
		}
		transcript = &decoded
	}
	if !request.resume && settings.Orchestrator.Enabled && transcript != nil {
		if err := checkRoleContextBudget(taskOptions, transcript); err != nil {
			return taskRunSetup{}, err
		}
	}
	effectiveModel := profile.Model
	if taskOptions.Model != "" {
		effectiveModel = taskOptions.Model
	}
	contextKey := modelContextKey(profile.Provider, effectiveModel, providerConfig)
	modelContext := transcript
	if saved.ModelContextKey == contextKey && hasSessionHistory(saved.ModelContext) {
		var decoded model.ResponseInput
		if err := json.Unmarshal(saved.ModelContext, &decoded); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode provider model context: %w", err)
		}
		modelContext = &decoded
	}
	return taskRunSetup{config: snap, saved: saved, settings: settings, profile: profile, effectiveModel: effectiveModel, taskOptions: taskOptions, transcript: transcript, modelContext: modelContext, contextKey: contextKey}, nil
}

// checkRoleContextBudget refuses to start an Orchestrator task whose inherited
// history already exceeds the target role's usable window when automatic
// compaction is off, so a Planning to Execution handoff never silently sends an
// over-budget request. With automatic compaction on, the agent compacts the
// history against the same role budget before its first request.
func checkRoleContextBudget(options agentgraph.TaskOptions, transcript *model.ResponseInput) error {
	if options.ContextWindow <= 0 || options.AutoCompact {
		return nil
	}
	usable := options.ContextWindow - options.ReserveOutputTokens
	if usable <= 0 {
		return nil
	}
	estimated := model.EstimateInputTokens(model.ModelRequest{Input: transcript})
	if estimated <= usable {
		return nil
	}
	return fmt.Errorf("session history is about %d tokens, above the %d-token budget of the selected Orchestrator role; enable automatic compaction, raise the role context window, or continue in a new context", estimated, usable)
}
