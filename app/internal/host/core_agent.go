package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func (c *Core) newTurnContext(setup *taskRunSetup, taskState TaskState) (*turnContext, error) {
	snap, profileID, profile, providerConfig := setup.config, setup.settings.ModelProfile, setup.profile, setup.provider
	client, err := snap.models.NewClient(profileID)
	if err != nil {
		return nil, err
	}
	maxOutputTokens := setup.taskOptions.MaxOutputTokens
	requester := &usageTrackingRequester{inner: client, modelName: profile.Model, maxOutputTokens: maxOutputTokens}
	requester.observe = func(ctx context.Context, o usageObservation) {
		agentID := "lead"
		state := taskState
		childWindow := int64(0)
		purpose := modelruntime.UsagePurposeFromContext(ctx)
		if link := taskState.delegation; link != nil {
			root, ok := c.runningTask(link.RootSessionID)
			if !ok || root.ExecutionID != link.RootExecutionID {
				c.logger.Error("missing root execution for child usage")
				return
			}
			childWindow = taskState.ContextWindow
			state, agentID = root, link.AgentID
			state.ReasoningEffort = taskState.ReasoningEffort
			if purpose == modelruntime.UsagePurposeMain {
				purpose = "subagent"
			}
		}
		c.onAgentUsageForTask(state, o, agentID, profileID, profile.Provider, purpose, modelruntime.RequestTraceFromContext(ctx), modelruntime.UsageTimingFromContext(ctx), childWindow)
	}
	compactor, _ := c.extensions.compactor.Get()
	contextBuilder, _ := c.extensions.context.Get()
	retryPolicy, _ := c.extensions.retry.Get()
	tracer, _ := c.extensions.tracer.Get()
	agent, err := agentloop.NewWithOptions(requester, c.registry, agentloop.AgentOptions{
		ID: "lead", Name: "Lead", Profile: profileID, Provider: profile.Provider, Model: profile.Model,
		Logger:              c.logger,
		Tracer:              tracer,
		BeforeFinalizeHooks: c.extensions.beforeFinalizeHooks,
		ContextContributors: c.extensions.contextContributors,
		CacheWire:           c.cacheWire.NewTask(taskState.ExecutionID, taskState.TaskID),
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
		SettledOutput:    c.settledOutput,
		ModelObserver: func(state agentloop.State, stage string, failure publicmodel.Failure) {
			c.onModelRecoveryEvent(context.Background(), taskState, state, stage, failure)
		},
		ProjectInstructionsForTask: c.projectInstructionsForTask,
		CustomInstructionProvider:  c.instructions() != nil,
		ProjectInstructionsForTool: c.projectInstructionsForTool,
		OnToolSkipped: func(ctx context.Context, state agentloop.State, call publicmodel.OutputFunctionCall, reason string) {
			identity := publictool.CallIdentityFromContext(ctx)
			c.emitWithContext(ctx, Event{
				Kind: EventToolSkipped, SessionID: taskState.SessionID, TaskID: identity.TaskID, ExecutionID: state.ExecutionID, AgentID: state.AgentID,
				Tool: ToolCall{
					ID: call.CallID, Name: call.Name, Outcome: publicmodel.OutcomeSkipped, Skipped: true, ExecutionID: state.ExecutionID, AgentID: state.AgentID,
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
			activeModel := state.Model
			if state.ModelOverride != "" {
				activeModel = state.ModelOverride
			}
			c.onModelStreamForTask(taskState, state.AgentID, state.AgentName, state.ModelProfile, state.Provider, activeModel, event)
		},
		CompactionObserver: func(event agentloop.ContextCompactionEvent) {
			details := &ContextCompactionDetails{
				Stage: event.Stage, Mode: event.Mode, Reason: event.Reason, Strategy: event.Strategy,
				BeforeTokens: event.BeforeTokens, AfterTokens: event.AfterTokens, Threshold: event.Threshold,
				Turns: event.Turns, Err: errorString(event.Error),
			}
			if event.Stage == "failed" {
				if errors.Is(event.Error, modelruntime.ErrTokenBudgetExceeded) {
					details.FailureReason = modelruntime.ErrTokenBudgetExceeded.Error()
				} else {
					details.FailureReason = publicmodel.CompactionFailureReason(event.Error)
				}
			}
			c.emitWithContext(context.Background(), Event{Kind: EventContextCompaction, TaskID: taskState.TaskID, ExecutionID: taskState.ExecutionID, SessionID: taskState.SessionID,
				Provider: profile.Provider, ModelProfile: profileID, Model: taskState.Model, Err: errorString(event.Error), Compaction: details})
		},
		Compactor:      compactor,
		ContextBuilder: contextBuilder,
		RetryPolicy:    retryPolicy,
	})
	if err != nil {
		return nil, err
	}
	runtime := &turnContext{resume: setup.resume, taskOptions: setup.taskOptions,
		checkpointReader: c.checkpoints, limiter: c.callbackLimiter, logger: c.logger,
		agent: agent, requester: requester, modelName: setup.effectiveModel,
	}
	runtime.Checkpoints = agentloop.SessionCheckpoints(runtime.Checkpoints, setup.saved.ID, c.commitExternalToolReply)
	runtime.SetSessionState(setup.saved.ID, setup.transcript, setup.modelContext, setup.taskOptions.ModelContextKey)
	return runtime, nil
}
