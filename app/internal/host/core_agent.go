package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) buildAgent(snap *runtimeSnapshot, profileID string, taskState TaskState) (*agentloop.Agent, *UsageTrackingRequester, publicmodel.ModelProfile, error) {
	if snap == nil {
		snap = c.currentConfig()
	}
	if snap == nil || snap.models == nil {
		return nil, nil, publicmodel.ModelProfile{}, errors.New("core configuration snapshot is unavailable")
	}
	profile, ok := snap.models.Profile(profileID)
	if !ok {
		return nil, nil, publicmodel.ModelProfile{}, fmt.Errorf("unknown model profile %q", profileID)
	}
	providerConfig, ok := snap.models.ProviderConfig(profile.Provider)
	if !ok {
		return nil, nil, publicmodel.ModelProfile{}, fmt.Errorf("unknown provider %q for model profile %q", profile.Provider, profileID)
	}
	client, err := snap.models.NewClient(profileID)
	if err != nil {
		return nil, nil, publicmodel.ModelProfile{}, err
	}
	requester := NewUsageTrackingRequester(client, "lead", profileID, profile.Provider, profile.Model)
	requester.SetMaxOutputTokens(profile.MaxOutputTokens)
	usageObserver := func(ctx context.Context, usage publicmodel.ResponseUsage, agentID, profile, provider, modelName string, estimatedInputTokens int64) {
		state := taskState
		identity := publictool.CallIdentityFromContext(ctx)
		if current, ok := c.StateForSession(identity.SessionID); ok {
			state = current
		}
		purpose := modelruntime.UsagePurposeFromContext(ctx)
		if link := taskState.delegation; link != nil {
			root, ok := c.StateForSession(link.RootSessionID)
			if !ok || root.ExecutionID != link.RootExecutionID {
				c.logger.Error("missing root execution for child usage")
				return
			}
			state, agentID = root, link.AgentID
			if purpose == modelruntime.UsagePurposeMain {
				purpose = "subagent"
			}
		}
		c.onAgentUsageForTask(state, usage, agentID, profile, provider, modelName, estimatedInputTokens, purpose, modelruntime.RequestTraceFromContext(ctx), modelruntime.UsageTimingFromContext(ctx))
	}
	requester.SetContextAgentUsageObserver(usageObserver)
	agent, err := agentloop.NewWithOptions(requester, c.registry, agentloop.AgentOptions{
		ID: "lead", Name: "Lead", Profile: profileID, Provider: profile.Provider, Model: profile.Model,
		Logger:              c.logger,
		Tracer:              c.tracer,
		BeforeFinalizeHooks: c.beforeFinalizeHooks,
		ContextContributors: c.contextContributors,
		CacheWire:           &c.cacheWire,
		LoadSteeringInputs: func(ctx context.Context, executionID string, finalizing bool) ([]agentloop.SteeringInput, error) {
			return c.loadSteeringInputs(ctx, taskState.SessionID, executionID, finalizing)
		},
		AcknowledgeSteeringInputs: func(ctx context.Context, executionID string, inputs []agentloop.SteeringInput) ([]agentloop.SteeringInput, error) {
			return c.acknowledgeSteeringInputs(ctx, taskState.SessionID, executionID, inputs)
		},
		Protocol: providerConfig.Protocol, ServerCompaction: providerConfig.ServerCompaction,
		LocalCompactionOnly: func(provider string) bool {
			cfg, _ := snap.models.ProviderConfig(provider)
			return cfg.LocalCompactionOnly
		},
		Media:            profile.MediaSupport(providerConfig.ExtendedAudio),
		AttachmentLimits: snap.attachmentLimits.Resolved(),
		Execution:        agentloop.ExecutionOptions(taskState.Execution),
		DurableApproval:  true,
		ModelObserver: func(state agentloop.State, stage string, failure publicmodel.Failure) {
			c.onModelRecoveryEvent(context.Background(), taskState.SessionID, state, stage, failure)
		},
		ProjectInstructionsForTask: c.projectInstructionsForTask,
		CustomInstructionProvider:  c.instructionProvider != nil,
		ProjectInstructionsForTool: c.projectInstructionsForTool,
		OnToolSkipped: func(ctx context.Context, state agentloop.State, call publicmodel.OutputFunctionCall, reason string) {
			identity := publictool.CallIdentityFromContext(ctx)
			c.emitWithContext(ctx, Event{
				Kind: EventToolSkipped, SessionID: taskState.SessionID, TaskID: identity.TaskID, ExecutionID: state.ExecutionID, AgentID: state.AgentID,
				Tool: ToolCall{
					ID: call.CallID, Name: call.Name, Skipped: true, ExecutionID: state.ExecutionID, AgentID: state.AgentID,
					Arguments: json.RawMessage(call.Arguments), Details: &publictool.ExecutionDetails{Output: reason},
				},
			})
		},
		ToolReadOnly: func(name string) bool {
			metadata, ok := c.registry.ToolMetadata(name)
			return ok && metadata.ReadOnly
		},
		ToolConcurrencySafe:   c.registry.IsConcurrencySafeCall,
		CurrentPermissionMode: func() string { return string(c.PermissionMode()) },
		StreamObserverFor: func(state agentloop.State, event publicmodel.ModelStreamEvent) {
			currentTask := taskState
			if current, ok := c.StateForSession(taskState.SessionID); ok {
				currentTask = current
			}
			activeModel := state.Model
			if state.ModelOverride != "" {
				activeModel = state.ModelOverride
			}
			c.onModelStreamForTask(currentTask, state.AgentID, state.AgentName, state.ModelProfile, state.Provider, activeModel, event)
		},
		CompactionObserver: func(event agentloop.ContextCompactionEvent) {
			currentTask := taskState
			if current, ok := c.StateForSession(taskState.SessionID); ok {
				currentTask = current
			}
			details := &ContextCompactionDetails{
				Stage: event.Stage, Mode: event.Mode, Reason: event.Reason, Strategy: event.Strategy,
				BeforeTokens: event.BeforeTokens, AfterTokens: event.AfterTokens, Threshold: event.Threshold,
				Turns: event.Turns, Err: errorString(event.Error),
			}
			if event.Stage == "failed" {
				details.FailureReason = publicmodel.CompactionFailureReason(event.Error)
			}
			c.emitWithContext(context.Background(), Event{Kind: EventContextCompaction, TaskID: currentTask.TaskID, ExecutionID: currentTask.ExecutionID, SessionID: currentTask.SessionID,
				Provider: profile.Provider, ModelProfile: profileID, Model: currentTask.Model, Err: errorString(event.Error), Compaction: details})
		},
		Compactor:      c.compactor,
		ContextBuilder: c.contextBuilder,
		RetryPolicy:    c.retryPolicy,
	})
	if err != nil {
		return nil, nil, publicmodel.ModelProfile{}, err
	}
	return agent, requester, profile, nil
}

func (c *Core) configureRuntime(profileID, reasoningEffort string, taskState TaskState) (*turnContext, publicmodel.ModelProfile, error) {
	return c.configureRuntimeWithSnapshot(c.currentConfig(), profileID, reasoningEffort, taskState)
}

func (c *Core) configureRuntimeWithSnapshot(snap *runtimeSnapshot, profileID, reasoningEffort string, taskState TaskState) (*turnContext, publicmodel.ModelProfile, error) {
	agent, requester, profile, err := c.buildAgent(snap, profileID, taskState)
	if err != nil {
		return nil, publicmodel.ModelProfile{}, err
	}
	runtime := &turnContext{checkpointReader: c.checkpoints, limiter: c.callbackLimiter, logger: c.logger, agent: agent, requester: requester, modelName: profile.Model, reasoningEffort: reasoningEffort}
	return runtime, profile, nil
}
