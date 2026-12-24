package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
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
	cursor, err := c.events.LatestRuntimeEventCursor(ctx, sessionID)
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
	submission, waiter, err := c.recoverSession(ctx, sessionID, recoveryOptions{wait: true, execution: options})
	if err != nil {
		return TaskResult{}, err
	}
	c.scheduleQueueDrain(sessionID)
	return c.waitForTurn(ctx, runtime, submission.ExecutionID, waiter)
}

func (c *Core) run(ctx context.Context, queued storage.QueuedTurn, request storedTurnRequest, input *model.ResponseInput) (outcome runOutcome) {
	sessionID, executionID, resume := queued.SessionID, queued.ExecutionID, request.Resume
	if c == nil || ctx == nil {
		return failedRun(errors.New("core and context are required"))
	}
	if sessionID == "" {
		return failedRun(errors.New("session id is required"))
	}
	if request.MaxToolRounds < 0 {
		return failedRun(errors.New("maximum tool rounds must not be negative"))
	}
	if err := validateExecutionOptions(request.Execution); err != nil {
		return failedRun(err)
	}
	if err := c.validatePermissionOverride(request.PermissionOverride); err != nil {
		return failedRun(err)
	}
	if executionID != "" && c.interruptRequested(executionID) {
		return failedRun(errors.Join(context.Canceled, errExecutionInterrupted))
	}
	c.settings.lifecycle.RLock()
	defer c.settings.lifecycle.RUnlock()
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
	setup, err := c.prepareTaskRun(ctx, taskRunConfig{
		sessionID: sessionID, maxRounds: request.MaxToolRounds, modelOverride: request.Model,
		executionOptions:   request.Execution,
		permissionOverride: request.PermissionOverride, extensions: request.Extensions,
		permissionLimit:        request.PermissionLimit,
		noInteractiveDecisions: request.NoInteractiveDecisions, responseText: request.ResponseText, resume: resume, executionID: executionID,
	})
	if err != nil {
		return failedRun(err)
	}
	saved, settings, profile := setup.saved, setup.settings, setup.profile
	effectiveModel, taskOptions := setup.effectiveModel, setup.taskOptions
	transcript, modelContext, contextKey := setup.transcript, setup.modelContext, setup.contextKey
	taskCtx, cancelTask := context.WithCancel(ctx)
	taskID, err := c.beginTask(taskCtx, sessionID, queued.QueueID, settings, profile, effectiveModel, taskOptions, saved.UpdatedAt, cancelTask)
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
		SessionID: sessionID, TaskID: taskState.TaskID, RunID: c.checkpoints.CheckpointID(sessionID),
		ExecutionID: taskOptions.ExecutionID, AgentID: "lead",
	})
	ctx = runtimepermission.WithPermissionMode(ctx, taskOptions.PermissionOverride)
	ctx = publictool.WithNoInteractiveDecisions(ctx, taskOptions.NoInteractiveDecisions)
	defer func() {
		if outcome.extensions == nil {
			outcome.extensions = taskOptions.Extensions
		}
		outcome.permissionMode = taskOptions.PermissionOverride
		outcome.noInteractive = taskOptions.NoInteractiveDecisions
	}()
	for _, open := range c.attemptHooks {
		if open == nil {
			continue
		}
		release, err := open(ctx, executionID)
		if err != nil {
			openErr := fmt.Errorf("open execution scope: %w", err)
			if resume {
				return runOutcome{Status: TaskPaused, Err: openErr}
			}
			return failedRun(openErr)
		}
		if release != nil {
			defer func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				outcome.cleanupErr = errors.Join(outcome.cleanupErr, release(cleanup))
			}()
		}
	}
	c.notifyTurnObservers(ctx, ext.TurnLifecycleEvent{
		Kind:        ext.TurnStarted,
		SessionID:   sessionID,
		ExecutionID: taskOptions.ExecutionID,
		Status:      string(TaskRunning),
	})
	ctx = runtimepermission.WithSessionPathGrantStore(ctx, runtimepermission.NewSessionPathGrantStore(saved.PathGrants))
	ctx = runtimepermission.WithSessionApprovalStore(ctx, runtimepermission.NewSessionApprovalStore(saved.Approvals))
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
	} else if err := c.budgets.SetExecutionTokenBudget(ctx, sessionID, taskOptions.ExecutionID, taskOptions.Execution.TokenBudget); err != nil {
		return failedRun(err)
	}
	ctx = WithTokenBudget(ctx, &executionTokenBudget{store: c.budgets, executionID: budgetID})
	if !resume {
		if err := c.resetTaskUsage(ctx, sessionID); err != nil {
			return failedRun(err)
		}
	}
	taskRuntime.SetSessionState(sessionID, transcript, modelContext, contextKey)
	taskRuntime.taskOptions = taskOptions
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
		err = c.replies.DeleteResumeInputs(runCtx, sessionID, taskRuntime.RunID())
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
	outcome = c.finishTaskRun(ctx, sessionID, executionID, response, err, taskRuntime)
	turnSpan.SetAttributes(observe.String("status", string(outcome.Status)))
	if outcome.Status == TaskFailed {
		turnSpan.SetStatus(observe.StatusError, "task_failed")
	} else {
		turnSpan.SetStatus(observe.StatusOK, "")
	}
	return outcome
}
