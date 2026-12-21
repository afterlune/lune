package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/agentruntime"
	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/observe"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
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
	runtime, err := c.OpenSessionRuntime(ctx, sessionID)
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

func (c *Core) run(ctx context.Context, sessionID string, maxRounds int, modelOverride string, executionOptions ExecutionOptions, executionOverride bool, permissionOverride, permissionLimit string, planMode bool, authorization publictool.PlanAuthorization, noInteractiveDecisions bool, responseText *publicmodel.ResponseText, resume bool, input *model.ResponseInput, queueID, executionID string) runOutcome {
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
	if executionID != "" && c.takeInterruptRequest(executionID) {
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
		permissionOverride: permissionOverride, planMode: planMode, authorization: authorization,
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
	ctx = publictool.WithPlanAuthorization(ctx, taskOptions.PlanAuthorization)
	ctx = publictool.WithNoInteractiveDecisions(ctx, taskOptions.NoInteractiveDecisions)
	if resume {
		if recoveryErr := c.checkToolRecovery(ctx, sessionID, taskState); recoveryErr != nil {
			var required *ToolRecoveryRequiredError
			if errors.As(recoveryErr, &required) {
				return runOutcome{Status: TaskPaused, Err: recoveryErr}
			}
			return failedRun(recoveryErr)
		}
	}
	taskRuntime, _, err := c.configureRuntimeWithSnapshot(setup.config, settings.ModelProfile, settings.ReasoningEffort, taskState)
	if err != nil {
		return failedRun(err)
	}
	if err := c.sessions.SetExecutionTokenBudget(ctx, sessionID, taskOptions.ExecutionID, taskOptions.Execution.TokenBudget); err != nil {
		return failedRun(err)
	}
	ctx = agentruntime.WithTokenBudget(ctx, &executionTokenBudget{store: c.sessions, executionID: taskOptions.ExecutionID})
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
	if resume {
		c.mu.RLock()
		taskRuntime.SetExecution(c.liveExecutions[taskRuntime.RunID()])
		c.mu.RUnlock()
	}
	var response *model.Response
	if resume {
		graphCtx, graphSpan := observe.Start(ctx, c.tracer, observe.SpanGraphRecover,
			observe.String("session_id", sessionID),
			observe.String("execution_id", taskOptions.ExecutionID),
		)
		var inputs []graph.ResumeInput
		inputs, err = c.graphResumeInputs(graphCtx, sessionID, taskRuntime.RunID(), true)
		if err == nil {
			response, err = taskRuntime.Resume(graphCtx, inputs)
		}
		if reconcileErr := c.reconcileGraphResumeInputs(graphCtx, sessionID, taskRuntime.RunID()); reconcileErr != nil {
			err = errors.Join(err, reconcileErr)
		}
		if err != nil {
			graphSpan.SetStatus(observe.StatusError, "recover_error")
		} else {
			graphSpan.SetStatus(observe.StatusOK, "")
		}
		graphSpan.End()
	} else {
		// A fresh graph starts its wait counter again. Receipts belong to the
		// previous execution and must not collide with this turn.
		graphCtx, graphSpan := observe.Start(ctx, c.tracer, observe.SpanGraphStep,
			observe.String("session_id", sessionID),
			observe.String("execution_id", taskOptions.ExecutionID),
		)
		err = c.sessions.DeleteGraphResumeInputs(graphCtx, sessionID, taskRuntime.RunID())
		if err == nil {
			response, err = taskRuntime.Respond(graphCtx, input)
		}
		if err != nil {
			graphSpan.SetStatus(observe.StatusError, "step_error")
		} else {
			graphSpan.SetStatus(observe.StatusOK, "")
		}
		graphSpan.End()
	}
	outcome := c.finishTaskRun(ctx, sessionID, executionID, taskOptions.ExecutionID, response, err, taskRuntime)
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
