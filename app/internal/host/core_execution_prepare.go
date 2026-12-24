package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type taskRunConfig struct {
	sessionID              string
	maxRounds              int
	modelOverride          string
	executionOptions       ExecutionOptions
	permissionOverride     string
	permissionLimit        string
	extensions             map[string]json.RawMessage
	noInteractiveDecisions bool
	responseText           *publicmodel.ResponseText
	resume                 bool
	executionID            string
}

type taskRunSetup struct {
	config         *runtimeSnapshot
	saved          Session
	settings       SessionSettings
	profile        publicmodel.ModelProfile
	effectiveModel string
	taskOptions    agentloop.TaskOptions
	transcript     *publicmodel.ResponseInput
	modelContext   *publicmodel.ResponseInput
}

// Check both when admitting a resume and when claiming it. A reload can
// replace the catalog between those two boundaries.
func (snap *runtimeSnapshot) validateResume(state agentloop.State) error {
	if state.TaskSettingsVersion != agentloop.CurrentTaskSettingsVersion {
		return checkpointSettingsVersionError(state.TaskSettingsVersion)
	}
	if state.ExecutionID == "" {
		return errors.New("paused task checkpoint is missing its execution identity")
	}
	if snap == nil || snap.models == nil {
		return errors.New("core configuration snapshot is unavailable")
	}
	profile, ok := snap.models.Profile(state.ModelProfile)
	if !ok || profile.Provider != state.Provider || profile.Model != state.Model {
		return fmt.Errorf("paused task model profile %q changed in config; restore the original profile before resuming", state.ModelProfile)
	}
	cfg, ok := snap.models.ProviderConfig(profile.Provider)
	effective := profile.Model
	if state.ModelOverride != "" {
		effective = state.ModelOverride
	}
	if !ok || state.ModelContextKey != modelruntime.ContextKey(profile.Provider, effective, cfg) ||
		state.Media != profile.MediaSupport(cfg.ExtendedAudio) {
		return errors.New("paused task model service or capabilities changed; restore the original configuration before resuming")
	}
	return nil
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
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return taskRunSetup{}, err
	}
	settings := saved.Settings
	var pendingState agentloop.State
	enforceBudget := false
	var turnExtensions map[string]json.RawMessage
	if request.resume {
		var ok bool
		pendingState, ok, err = c.pendingState(ctx, request.sessionID)
		if err != nil {
			return taskRunSetup{}, fmt.Errorf("inspect paused task settings: %w", err)
		}
		if !ok {
			return taskRunSetup{}, errors.New("no paused task exists in this session")
		}
		if err := snap.validateResume(pendingState); err != nil {
			return taskRunSetup{}, err
		}
		settings.ModelProfile = pendingState.ModelProfile
		settings.ReasoningEffort = pendingState.ReasoningEffort
		// Only the frozen task settings matter when resuming.
		settings.Extensions = nil
	} else {
		resolved, resolveErr := c.resolveTurnSettings(settings, TurnSettingsIntent{
			ModelOverride: request.modelOverride, Extensions: request.extensions,
		}, snap)
		err = resolveErr
		if err != nil {
			return taskRunSetup{}, err
		}
		settings = resolved.SessionSettings
		enforceBudget = resolved.EnforceContextBudget
		turnExtensions = resolved.Extensions
	}
	profile, ok := snap.models.Profile(settings.ModelProfile)
	if !ok {
		return taskRunSetup{}, fmt.Errorf("session model profile %q is not configured", settings.ModelProfile)
	}
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return taskRunSetup{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	if request.resume {
		settings, err = c.normalizeSessionModelSettingsWithCatalog(snap.models, settings)
	} else {
		settings, err = c.normalizeSessionSettingsWithSnapshot(snap, settings)
	}
	if err != nil {
		return taskRunSetup{}, err
	}
	profile, _ = snap.models.Profile(settings.ModelProfile)
	var taskOptions agentloop.TaskOptions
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
			capped, err := c.capPermissionMode(PermissionMode(taskOptions.PermissionOverride), PermissionMode(request.permissionLimit))
			if err != nil {
				return taskRunSetup{}, err
			}
			taskOptions.PermissionOverride = string(capped)
		}
		request.maxRounds = taskOptions.MaxToolRounds
	} else {
		effective, resolveErr := modelBudget(snap.taskDefaults, settings, profile.ContextWindow)
		if resolveErr != nil {
			return taskRunSetup{}, resolveErr
		}
		taskOptions = agentloop.TaskOptions{
			MaxToolRounds: request.maxRounds, ReasoningEffort: settings.ReasoningEffort,
			FastMode: settings.FastMode,
			Model:    request.modelOverride, PersonalInstructions: snap.personalInstructions,
			Goal: effective.Goal, ContextWindow: effective.ContextWindow,
			ReserveOutputTokens: effective.ReserveOutputTokens, AutoCompact: effective.AutoCompact,
			AutoCompactThreshold:   effective.AutoCompactThreshold,
			LastInputTokens:        latestLeadInputTokens(saved.UsageRequests, profile.Provider, settings.ModelProfile),
			PermissionOverride:     request.permissionOverride,
			Extensions:             turnExtensions,
			NoInteractiveDecisions: request.noInteractiveDecisions,
			ResponseText:           clonePublicResponseText(request.responseText),
		}
	}
	taskOptions.Execution = agentloop.ExecutionOptions(request.executionOptions)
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
		instructions, instructionErr := c.initialProjectInstructionsForTask(ctx, request.sessionID, taskOptions.ExecutionID)
		if instructionErr != nil {
			return taskRunSetup{}, fmt.Errorf("load workspace AGENTS.md: %w", instructionErr)
		}
		taskOptions.ProjectInstructionsReady = true
		taskOptions.ProjectInstructions = instructions
	}
	var transcript *publicmodel.ResponseInput
	if len(saved.History) > 0 && string(saved.History) != "null" {
		var decoded publicmodel.ResponseInput
		if err := json.Unmarshal(saved.History, &decoded); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode session history: %w", err)
		}
		transcript = &decoded
	}
	effectiveModel := profile.Model
	if taskOptions.Model != "" {
		effectiveModel = taskOptions.Model
	}
	taskOptions.ModelContextKey = modelruntime.ContextKey(profile.Provider, effectiveModel, providerConfig)
	modelContext, err := workingContext(saved, taskOptions.ModelContextKey, transcript)
	if err != nil {
		return taskRunSetup{}, err
	}
	if !request.resume && enforceBudget && modelContext != nil {
		if err := checkContextBudget(taskOptions, modelContext); err != nil {
			return taskRunSetup{}, err
		}
	}
	return taskRunSetup{config: snap, saved: saved, settings: settings, profile: profile, effectiveModel: effectiveModel, taskOptions: taskOptions, transcript: transcript, modelContext: modelContext}, nil
}

// checkContextBudget refuses to start a task whose inherited history already
// exceeds the resolved usable window when automatic compaction is off, so a
// role or profile handoff never silently sends an over-budget request.
func checkContextBudget(options agentloop.TaskOptions, transcript *publicmodel.ResponseInput) error {
	if options.ContextWindow <= 0 || options.AutoCompact {
		return nil
	}
	usable := options.ContextWindow - options.ReserveOutputTokens
	if usable <= 0 {
		return nil
	}
	estimated := modelruntime.EstimateInputTokens(publicmodel.ModelRequest{Input: transcript})
	if estimated <= usable {
		return nil
	}
	return fmt.Errorf("session history is about %d tokens, above the %d-token budget of the selected model settings; enable automatic compaction, raise the context window, or continue in a new context", estimated, usable)
}
