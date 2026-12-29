package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// taskRunSetup binds the settings, provider and history once, before
// claiming in-process ownership. It is local to one execution attempt.
type taskRunSetup struct {
	resume         *checkpointSummary
	config         *runtimeSnapshot
	saved          Session
	settings       SessionSettings
	profile        publicmodel.ModelProfile
	provider       modelruntime.ProviderConfig
	effectiveModel string
	taskOptions    agentloop.TaskOptions
	transcript     *publicmodel.ResponseInput
	modelContext   *publicmodel.ResponseInput
}

// Account-backed providers include the account ID in their provider name.
// For API keys there is no portable account ID. Refuse credential changes
// during a turn even for protocols whose history is portable between keys.
func modelBinding(profile publicmodel.ModelProfile, cfg modelruntime.ProviderConfig, override string) string {
	identity, _ := json.Marshal([]string{modelruntime.ContextKey(profile.Provider, profile.Model, cfg), override, cfg.APIKey})
	return fmt.Sprintf("%x", sha256.Sum256(identity))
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
	if !ok || state.ModelBinding != modelBinding(profile, cfg, state.ModelOverride) || state.ModelContextKey != modelruntime.ContextKey(profile.Provider, effective, cfg) ||
		state.Media != profile.MediaSupport(cfg.ExtendedAudio) {
		return errors.New("paused task model service or capabilities changed; restore the original configuration before resuming")
	}
	return nil
}

func (c *Core) prepareTaskRun(ctx context.Context, sessionID, executionID string, request storedTurnRequest) (taskRunSetup, error) {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return taskRunSetup{}, errors.New("core configuration snapshot is unavailable")
	}
	request.Model = strings.TrimSpace(request.Model)
	load := c.getSession
	if request.Resume {
		load = c.sessionHeader
	} else if db, ok := c.sessions.(storage.ConversationStore); ok {
		load = func(ctx context.Context, id string) (Session, error) {
			sn, err := db.ExecutionSession(ctx, id, c.workspace)
			if err != nil {
				return Session{}, err
			}
			return c.decodeSession(ctx, *sn)
		}
	}
	saved, err := load(ctx, sessionID)
	if err != nil {
		return taskRunSetup{}, err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return taskRunSetup{}, err
	}
	ceiling, err := c.limitAnalysis(saved, PermissionMode(request.PermissionLimit))
	if err != nil {
		return taskRunSetup{}, err
	}
	request.PermissionLimit = string(ceiling)
	settings := request.Settings
	var prior checkpointSummary
	if request.Resume {
		var ok bool
		prior, ok, err = c.checkpoints.pendingSummary(ctx, sessionID)
		if err != nil {
			return taskRunSetup{}, fmt.Errorf("inspect paused task settings: %w", err)
		}
		if !ok {
			return taskRunSetup{}, errors.New("no paused task exists in this session")
		}
		pendingState := prior.State.State
		if err := snap.validateResume(pendingState); err != nil {
			return taskRunSetup{}, err
		}
		settings.ModelProfile = pendingState.ModelProfile
		settings.ReasoningEffort = pendingState.ReasoningEffort
		// Only the frozen task settings matter when resuming.
		settings.Extensions = nil
		settings, err = c.normalizeSessionModelSettingsWithCatalog(snap.models, settings)
	} else {
		settings, err = c.normalizeSessionSettingsWithSnapshot(snap, settings)
	}
	if err != nil {
		return taskRunSetup{}, err
	}
	profile, _ := snap.models.Profile(settings.ModelProfile)
	var taskOptions agentloop.TaskOptions
	if request.Resume {
		taskOptions = taskOptionsFromState(prior.State.State)
		if taskOptions.PermissionOverride == "" {
			switch {
			case request.PermissionOverride != "":
				taskOptions.PermissionOverride = request.PermissionOverride
			case settings.PermissionMode != "":
				taskOptions.PermissionOverride = settings.PermissionMode
			default:
				taskOptions.PermissionOverride = string(c.PermissionMode())
			}
		}

	} else {
		provider, ok := snap.models.ProviderConfig(profile.Provider)
		if !ok || request.ModelBinding != modelBinding(profile, provider, request.Model) {
			return taskRunSetup{}, errors.New("queued task model or account changed after submission")
		}
		taskOptions, err = snap.newTaskOptions(settings, profile, executionID)
		if err != nil {
			return taskRunSetup{}, err
		}
		taskOptions.Model = request.Model
		taskOptions.MaxToolRounds = request.MaxToolRounds
		taskOptions.PermissionOverride = request.PermissionOverride
		taskOptions.Extensions = request.Extensions
		taskOptions.ResponseText = clonePublicResponseText(request.ResponseText)
	}
	mode, err := c.restrictPermissions(PermissionMode(request.PermissionLimit), taskOptions.PermissionOverride, request.PermissionOverride)
	if err != nil {
		return taskRunSetup{}, err
	}
	taskOptions.PermissionOverride = string(mode)
	taskOptions.NoInteractiveDecisions = taskOptions.NoInteractiveDecisions || request.NoInteractiveDecisions
	taskOptions.Execution = agentloop.ExecutionOptions(request.Execution)
	if request.Resume {
		if executionID != "" && executionID != taskOptions.ExecutionID {
			return taskRunSetup{}, errors.New("queued recovery execution id does not match the paused checkpoint")
		}
	} else {
		instructions, instructionErr := c.initialProjectInstructionsForTask(ctx, sessionID, taskOptions.ExecutionID)
		if instructionErr != nil {
			return taskRunSetup{}, fmt.Errorf("load workspace AGENTS.md: %w", instructionErr)
		}
		taskOptions.ProjectInstructionsReady = true
		taskOptions.ProjectInstructions = instructions
	}
	setup, err := snap.bindTask(saved, settings, profile, taskOptions, request.Resume)
	if err != nil {
		return taskRunSetup{}, err
	}
	if !request.Resume && saved.prefix.Transcript.Count != 0 && setup.transcript == nil && setup.modelContext == nil {
		// A provider switch with no portable summary needs the display history.
		full, err := c.getSession(ctx, sessionID)
		if err != nil {
			return taskRunSetup{}, err
		}
		if !full.UpdatedAt.Equal(saved.UpdatedAt) {
			return taskRunSetup{}, storage.ErrCheckpointConflict
		}
		setup, err = snap.bindTask(full, settings, profile, taskOptions, false)
		if err != nil {
			return taskRunSetup{}, err
		}
	}
	if request.Resume {
		setup.resume = &prior
	} else if request.EnforceBudget && setup.modelContext != nil {
		if err := checkContextBudget(setup.taskOptions, setup.modelContext); err != nil {
			return taskRunSetup{}, err
		}
	}
	return setup, nil
}

func (snap *runtimeSnapshot) newTaskOptions(settings SessionSettings, profile publicmodel.ModelProfile, executionID string) (agentloop.TaskOptions, error) {
	budget, err := modelBudget(snap.taskDefaults, settings, profile.ContextWindow)
	if err != nil {
		return agentloop.TaskOptions{}, err
	}
	if executionID == "" {
		executionID, err = newID()
		if err != nil {
			return agentloop.TaskOptions{}, err
		}
	}
	return agentloop.TaskOptions{
		ExecutionID: executionID, ReasoningEffort: settings.ReasoningEffort, FastMode: settings.FastMode,
		PersonalInstructions: snap.personalInstructions, Goal: budget.Goal,
		ContextWindow: budget.ContextWindow, ReserveOutputTokens: budget.ReserveOutputTokens,
		AutoCompact: budget.AutoCompact, AutoCompactThreshold: budget.AutoCompactThreshold,
	}, nil
}

func (snap *runtimeSnapshot) bindTask(saved Session, settings SessionSettings, profile publicmodel.ModelProfile, taskOptions agentloop.TaskOptions, resume bool) (taskRunSetup, error) {
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return taskRunSetup{}, fmt.Errorf("provider %q is not configured", profile.Provider)
	}
	effectiveModel := profile.Model
	if taskOptions.Model != "" {
		effectiveModel = taskOptions.Model
	}
	taskOptions.Protocol = providerConfig.Protocol
	taskOptions.ServerCompaction = providerConfig.ServerCompaction
	taskOptions.ModelBinding = modelBinding(profile, providerConfig, taskOptions.Model)
	taskOptions.ModelContextKey = modelruntime.ContextKey(profile.Provider, effectiveModel, providerConfig)
	setup := taskRunSetup{config: snap, provider: providerConfig, saved: saved, settings: settings, profile: profile, effectiveModel: effectiveModel, taskOptions: taskOptions}
	// The kernel restores both conversations from the checked revision.
	if resume {
		return setup, nil
	}
	if len(saved.AgentContext) > 0 {
		if err := json.Unmarshal(saved.AgentContext, &taskOptions.Conversation); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode agent context: %w", err)
		}
	}
	taskOptions.Origins = saved.Origins
	taskOptions.Prefix = saved.prefix
	var transcript *publicmodel.ResponseInput
	if len(saved.History) > 0 && string(saved.History) != "null" {
		var decoded publicmodel.ResponseInput
		if err := json.Unmarshal(saved.History, &decoded); err != nil {
			return taskRunSetup{}, fmt.Errorf("decode session history: %w", err)
		}
		transcript = &decoded
	}
	if contextengine.HasHistory(saved.ModelContext) && saved.ModelContextKey != taskOptions.ModelContextKey {
		taskOptions.Prefix.Context = storage.HistoryPrefix{}
	}
	modelContext, err := workingContext(saved, taskOptions.ModelContextKey, transcript)
	if err != nil {
		return taskRunSetup{}, err
	}
	if modelContext != nil && modelContext.ItemCount() < taskOptions.Prefix.Context.Count {
		taskOptions.Prefix.Context = storage.HistoryPrefix{}
	}
	setup.taskOptions, setup.transcript, setup.modelContext = taskOptions, transcript, modelContext
	return setup, nil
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

// Only the root task may consult its session's retained observations. Use
// the frozen service (including account), independent of the model name.
func (c *Core) withInvocationHistory(ctx context.Context, setup *taskRunSetup) context.Context {
	saved := &setup.saved
	if saved.Delegation != nil || saved.ID == "" || setup.profile.Provider == "" {
		return publictool.WithInvocationHistory(ctx, publictool.InvocationHistory{})
	}
	session, execution := saved.ID, setup.taskOptions.ExecutionID
	workspace := saved.WorkspaceIdentity
	service := modelBinding(publicmodel.ModelProfile{Provider: setup.profile.Provider}, setup.provider, "")
	identity, _ := json.Marshal([]string{service, c.workspace, workspace, c.PermissionProvider().Fingerprint()})
	return publictool.WithInvocationHistory(ctx, publictool.InvocationHistory{
		Binding: fmt.Sprintf("%x", sha256.Sum256(identity)),
		Retained: func(ctx context.Context, refs []publictool.InvocationRef) ([]bool, error) {
			caller := publictool.CallIdentityFromContext(ctx)
			ok := make([]bool, len(refs))
			if caller.SessionID != session || caller.ExecutionID != execution || caller.AgentID != "lead" || caller.PermissionMode == "" {
				return ok, nil
			}
			current, err := c.observedWorkspaceIdentity()
			if err != nil || current != workspace {
				return ok, err
			}
			type key struct{ execution, invocation string }
			pending := make(map[key]int)
			for i, ref := range refs {
				if ref.ExecutionID == "" || ref.InvocationID == "" || ref.Permission == "" {
					continue
				}
				allowed, err := c.capPermissionMode(PermissionMode(ref.Permission), PermissionMode(caller.PermissionMode))
				if err != nil {
					return nil, err
				}
				if string(allowed) != ref.Permission {
					continue
				}
				if ref.ExecutionID == execution {
					// The active task owns its observations before transcript commit.
					ok[i] = true
					continue
				}
				k := key{ref.ExecutionID, ref.InvocationID}
				if _, dup := pending[k]; dup {
					return nil, errors.New("duplicate command origin")
				}
				pending[k] = i
			}
			if len(pending) == 0 {
				return ok, nil
			}
			err = c.sessions.VisitTranscriptInvocations(ctx, session, c.workspace, func(exec, inv string) bool {
				k := key{exec, inv}
				if i, found := pending[k]; found {
					ok[i] = true
					delete(pending, k)
				}
				return len(pending) != 0
			})
			return ok, err
		},
	})
}
