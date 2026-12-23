package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/agentruntime"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/observe"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) RunTask(ctx context.Context, request TaskRequest) (TaskResult, error) {
	if c == nil || ctx == nil {
		return TaskResult{}, errors.New("core and context are required")
	}
	return c.runSynchronous(ctx, request)
}

func (c *Core) ResumeTask(ctx context.Context, sessionID string, options ...ExecutionOptions) (TaskResult, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return TaskResult{}, errors.New("core, context, and session id are required")
	}
	// Register the synchronous waiter before a drain can claim an answered wait.
	runtime, err := c.openSessionRuntime(ctx, sessionID, openForResume)
	if err != nil {
		return TaskResult{}, err
	}
	defer runtime.Close(context.Background())
	cursor, err := c.sessions.LatestRuntimeEventCursor(ctx, sessionID)
	if err != nil {
		return TaskResult{}, err
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	events, err := runtime.subscribeEvents(streamCtx, cursor, false, false)
	if err != nil {
		return TaskResult{}, err
	}
	go func() {
		for range events {
		}
	}()
	submission, waiter, err := c.recoverSession(ctx, sessionID, true, options...)
	if err != nil {
		return TaskResult{}, err
	}
	c.scheduleQueueDrain(sessionID)
	return c.waitForTurn(ctx, runtime, submission.ExecutionID, waiter)
}

func (c *Core) run(ctx context.Context, sessionID string, maxRounds int, modelOverride string, executionOptions ExecutionOptions, executionOverride bool, permissionOverride, permissionLimit string, extensions map[string]json.RawMessage, noInteractiveDecisions bool, responseText *publicmodel.ResponseText, resume bool, input *model.ResponseInput, queueID, executionID string) runOutcome {
	if c == nil || ctx == nil {
		return failedRun(errors.New("core and context are required"))
	}
	if sessionID == "" {
		return failedRun(errors.New("session id is required"))
	}
	if maxRounds < 0 {
		return failedRun(errors.New("maximum tool rounds must not be negative"))
	}
	if err := validateExecutionOptions(executionOptions); err != nil {
		return failedRun(err)
	}
	if err := c.validatePermissionOverride(permissionOverride); err != nil {
		return failedRun(err)
	}
	if executionID != "" && c.interruptRequested(executionID) {
		return failedRun(errors.Join(context.Canceled, errExecutionInterrupted))
	}
	c.runtimeConfigMu.RLock()
	defer c.runtimeConfigMu.RUnlock()
	if c.workspaceCoordinator != nil && c.workspace != "" {
		use, err := c.workspaceCoordinator.AcquireWorkspaceUse(ctx, c.workspace)
		if err != nil {
			return failedRun(fmt.Errorf("acquire workspace use lease: %w", err))
		}
		defer func() { _ = use.Release(context.WithoutCancel(ctx)) }()
	}
	c.mu.RLock()
	closed := c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return failedRun(errors.New("core is closed"))
	}
	ctx = c.withSessionLeaseContext(ctx, sessionID)
	setup, err := c.prepareTaskRun(ctx, taskRunConfig{
		sessionID: sessionID, maxRounds: maxRounds, modelOverride: modelOverride,
		executionOptions: executionOptions, executionOverride: executionOverride,
		permissionOverride: permissionOverride, extensions: extensions,
		permissionLimit:        permissionLimit,
		noInteractiveDecisions: noInteractiveDecisions, responseText: responseText, resume: resume, executionID: executionID,
	})
	if err != nil {
		return failedRun(err)
	}
	saved, settings, profile := setup.saved, setup.settings, setup.profile
	effectiveModel, taskOptions := setup.effectiveModel, setup.taskOptions
	transcript, modelContext, contextKey := setup.transcript, setup.modelContext, setup.contextKey
	taskCtx, cancelTask := context.WithCancel(ctx)
	taskID, err := c.beginTask(taskCtx, sessionID, queueID, settings, profile, effectiveModel, taskOptions, saved.UpdatedAt, cancelTask)
	if err != nil {
		cancelTask()
		return failedRun(err)
	}
	defer c.endTask(sessionID, taskID, cancelTask)
	ctx = taskCtx
	taskState, _ := c.StateForSession(sessionID)
	taskState.delegation = saved.Delegation
	ctx, turnSpan := observe.Start(ctx, c.tracer, observe.SpanTurn,
		observe.String("session_id", sessionID),
		observe.String("execution_id", taskOptions.ExecutionID),
		observe.Bool("resumed", resume),
	)
	defer turnSpan.End()
	ctx = publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: sessionID, TaskID: taskState.TaskID, RunID: c.runtime.CheckpointID(sessionID),
		ExecutionID: taskOptions.ExecutionID, AgentID: "lead",
	})
	c.notifyTurnObservers(ctx, ext.TurnLifecycleEvent{
		Kind:        ext.TurnStarted,
		SessionID:   sessionID,
		ExecutionID: taskOptions.ExecutionID,
		Status:      string(TaskRunning),
	})
	ctx = runtimepermission.WithSessionPathGrantStore(ctx, runtimepermission.NewSessionPathGrantStore(saved.PathGrants))
	ctx = runtimepermission.WithSessionApprovalStore(ctx, runtimepermission.NewSessionApprovalStore(saved.Approvals))
	ctx = runtimepermission.WithPermissionMode(ctx, taskOptions.PermissionOverride)
	ctx = publictool.WithNoInteractiveDecisions(ctx, taskOptions.NoInteractiveDecisions)
	if resume {
		if recoveryErr := c.checkToolRecovery(ctx, sessionID, taskState); recoveryErr != nil {
			// A failed ledger read cannot establish that the turn is safe to finish.
			return runOutcome{Status: TaskPaused, Err: recoveryErr}
		}
	}
	taskRuntime, _, err := c.configureRuntimeWithSnapshot(setup.config, settings.ModelProfile, settings.ReasoningEffort, taskState)
	if err != nil {
		return failedRun(err)
	}
	budgetID := taskOptions.ExecutionID
	if link := saved.Delegation; link != nil {
		if root, ok := c.StateForSession(link.RootSessionID); !ok || root.ExecutionID != link.RootExecutionID || root.Status != TaskRunning {
			return failedRun(errors.New("subagent root execution is not running"))
		}
		budgetID = link.RootExecutionID
	} else if err := c.sessions.SetExecutionTokenBudget(ctx, sessionID, taskOptions.ExecutionID, taskOptions.Execution.TokenBudget); err != nil {
		return failedRun(err)
	}
	ctx = agentruntime.WithTokenBudget(ctx, &executionTokenBudget{store: c.sessions, executionID: budgetID})
	if !resume {
		if err := c.resetTaskUsage(ctx, sessionID); err != nil {
			return failedRun(err)
		}
	}
	taskRuntime.SetSessionState(sessionID, transcript, modelContext, contextKey)
	taskRuntime.SetTaskOptions(taskOptions)
	taskRuntime.SetHistorySaver(func(id string, transcript, modelContext *model.ResponseInput, key string, agentContext json.RawMessage) error {
		return c.setSessionConversation(context.WithoutCancel(ctx), id, transcript, modelContext, key, agentContext)
	})
	defer taskRuntime.SetHistorySaver(nil)
	taskRuntime.DeferCompletedCleanup(queueID != "")
	var response *model.Response
	if resume {
		runCtx, runSpan := observe.Start(ctx, c.tracer, observe.SpanAgentResume,
			observe.String("session_id", sessionID),
			observe.String("execution_id", taskOptions.ExecutionID),
		)
		var reply *storage.ResumeInput
		reply, err = c.pendingReply(runCtx, sessionID)
		if err == nil {
			response, err = taskRuntime.Resume(runCtx, reply)
		}
		if err != nil {
			runSpan.SetStatus(observe.StatusError, "recover_error")
		} else {
			runSpan.SetStatus(observe.StatusOK, "")
		}
		runSpan.End()
	} else {
		runCtx, runSpan := observe.Start(ctx, c.tracer, observe.SpanAgentRun,
			observe.String("session_id", sessionID),
			observe.String("execution_id", taskOptions.ExecutionID),
		)
		err = c.sessions.DeleteResumeInputs(runCtx, sessionID, taskRuntime.RunID())
		if err == nil {
			response, err = taskRuntime.Respond(runCtx, input)
		}
		if err != nil {
			runSpan.SetStatus(observe.StatusError, "step_error")
		} else {
			runSpan.SetStatus(observe.StatusOK, "")
		}
		runSpan.End()
	}
	outcome := c.finishTaskRun(ctx, sessionID, executionID, response, err, taskRuntime)
	turnSpan.SetAttributes(observe.String("status", string(outcome.Status)))
	if outcome.Status == TaskFailed {
		turnSpan.SetStatus(observe.StatusError, "task_failed")
	} else {
		turnSpan.SetStatus(observe.StatusOK, "")
	}
	kind := ext.TurnFinished
	if outcome.Status == TaskPaused {
		kind = ext.TurnPaused
	}
	c.notifyTurnObservers(ctx, ext.TurnLifecycleEvent{
		Kind:        kind,
		SessionID:   sessionID,
		ExecutionID: taskOptions.ExecutionID,
		Status:      string(outcome.Status),
	})
	return outcome

}
