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
	events, err := runtime.SubscribeEvents(streamCtx, cursor)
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
	return c.waitForTurn(ctx, runtime, submission.ExecutionID, waiter)
}

// HasTurnScope reports whether the host installed the named workflow checks.
func (c *Core) HasTurnScope(key string) bool { return c.startScope(key) != nil }

func (c *Core) startScope(key string) *ext.TurnScope {
	for i := range c.extensions.turnScopes {
		scope := &c.extensions.turnScopes[i]
		if scope.Key == key {
			return scope
		}
	}
	return nil
}

func (c *Core) run(ctx context.Context, queued storage.QueuedTurn, request storedTurnRequest, input *model.ResponseInput) (outcome runOutcome) {
	sessionID, executionID, resume := queued.SessionID, queued.ExecutionID, request.Resume
	// A failure before resuming the loop is not a terminal outcome. Keep the
	// checkpoint, outstanding approvals and tool receipts intact.
	reject := func(err error) runOutcome {
		if resume {
			return runOutcome{Status: TaskPaused, rejected: true, Err: err}
		}
		return failedRun(err)
	}
	if c == nil || ctx == nil {
		return reject(errors.New("core and context are required"))
	}
	if sessionID == "" {
		return reject(errors.New("session id is required"))
	}
	if request.MaxToolRounds < 0 {
		return reject(errors.New("maximum tool rounds must not be negative"))
	}
	if err := validateExecutionOptions(request.Execution); err != nil {
		return reject(err)
	}
	if err := c.validatePermissionOverride(request.PermissionOverride); err != nil {
		return reject(err)
	}
	if !resume && executionID != "" && c.interruptRequested(queued.SessionID, executionID) {
		return reject(errors.Join(context.Canceled, errExecutionInterrupted))
	}
	c.settings.lifecycle.RLock()
	defer c.settings.lifecycle.RUnlock()
	if c.workspaceCoordinator != nil && c.workspace != "" {
		use, err := c.workspaceCoordinator.AcquireWorkspaceUse(ctx, c.workspace)
		if err != nil {
			return reject(fmt.Errorf("acquire workspace use lease: %w", err))
		}
		defer func() { outcome.cleanupErr = errors.Join(outcome.cleanupErr, use.Release(context.WithoutCancel(ctx))) }()
	}
	c.mu.RLock()
	closed := c.closed || c.closing
	c.mu.RUnlock()
	if closed {
		return reject(errors.New("core is closed"))
	}
	setup, err := c.prepareTaskRun(ctx, sessionID, executionID, request)
	if err != nil {
		return reject(err)
	}
	saved, taskOptions := setup.saved, setup.taskOptions
	ctx = c.withInvocationHistory(ctx, saved, taskOptions.ExecutionID, setup.profile.Provider, setup.provider)
	if check := request.Check; !resume && check != nil {
		scope := c.startScope(check.Scope)
		if scope == nil {
			return reject(errors.New("required start condition unavailable"))
		}
		if saved.UpdatedAt.UnixNano() != request.SourceVersion {
			return reject(storage.ErrSourceChanged)
		}
		checkCtx := publictool.WithCallIdentity(ctx, publictool.CallIdentity{SessionID: sessionID, ExecutionID: executionID, AgentID: "lead", PermissionMode: taskOptions.PermissionOverride})
		if err := scope.Check(checkCtx, sessionID, check.Data); err != nil {
			return reject(err)
		}
	}
	if err := c.extensions.checkTurn(ctx, sessionID, taskOptions.Extensions); err != nil {
		// A rejected resume must retain the checkpoint and outstanding tool receipts.
		status := TaskCancelled
		if resume {
			status = TaskPaused
		}
		return runOutcome{
			Status: status, rejected: true, Err: err, extensions: taskOptions.Extensions,
			permissionMode: taskOptions.PermissionOverride, noInteractive: taskOptions.NoInteractiveDecisions,
		}
	}
	taskCtx, cancelTask := context.WithCancel(ctx)
	taskState, err := c.beginTask(taskCtx, queued.QueueID, &setup, cancelTask)
	if err != nil {
		cancelTask()
		return reject(err)
	}
	defer c.endTask(sessionID, taskState.TaskID, cancelTask)
	ctx = taskCtx
	taskState.delegation = saved.Delegation
	tracer, _ := c.extensions.tracer.Get()
	ctx, turnSpan := observe.Start(ctx, tracer, observe.SpanTurn,
		observe.String("session_id", sessionID),
		observe.String("execution_id", taskOptions.ExecutionID),
		observe.Bool("resumed", resume),
	)
	defer turnSpan.End()
	ctx = publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: sessionID, TaskID: taskState.TaskID, RunID: c.checkpoints.CheckpointID(sessionID),
		ExecutionID: taskOptions.ExecutionID, AgentID: "lead",
	})
	ctx = publictool.WithPermissionMode(ctx, taskOptions.PermissionOverride)
	ctx = publictool.WithNoInteractiveDecisions(ctx, taskOptions.NoInteractiveDecisions)
	defer func() {
		if outcome.extensions == nil {
			outcome.extensions = taskOptions.Extensions
		}
		outcome.permissionMode = taskOptions.PermissionOverride
		outcome.noInteractive = taskOptions.NoInteractiveDecisions
	}()
	for _, open := range c.extensions.attemptHooks {
		if open == nil {
			continue
		}
		release, err := open(ctx, executionID)
		if err != nil {
			return reject(fmt.Errorf("open execution scope: %w", err))
		}
		if release != nil {
			defer func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				outcome.cleanupErr = errors.Join(outcome.cleanupErr, release(cleanup))
			}()
		}
	}
	c.extensions.notify(ctx, ext.TurnLifecycleEvent{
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
	taskRuntime, err := c.newTurnContext(&setup, taskState)
	if err != nil {
		return reject(err)
	}
	if err := c.bindBudget(ctx, taskRuntime, &setup); err != nil {
		return reject(err)
	}
	if !resume {
		if err := c.resetTaskUsage(ctx, sessionID); err != nil {
			return reject(err)
		}
	}
	response, err := c.driveAttempt(ctx, taskRuntime, taskState, input, resume, tracer)
	outcome = taskRuntime.outcome(ctx, response, err)
	turnSpan.SetAttributes(observe.String("status", string(outcome.Status)))
	if outcome.Status == TaskFailed {
		turnSpan.SetStatus(observe.StatusError, "task_failed")
	} else {
		turnSpan.SetStatus(observe.StatusOK, "")
	}
	return outcome
}

func (c *Core) driveAttempt(ctx context.Context, runtime *turnContext, state TaskState, input *model.ResponseInput, resume bool, tracer observe.Tracer) (response *model.Response, err error) {
	kind, reason := observe.SpanAgentRun, "step_error"
	if resume {
		kind, reason = observe.SpanAgentResume, "recover_error"
	}
	ctx, span := observe.Start(ctx, tracer, kind, observe.String("session_id", state.SessionID), observe.String("execution_id", state.ExecutionID))
	defer func() {
		if err != nil {
			span.SetStatus(observe.StatusError, reason)
		} else {
			span.SetStatus(observe.StatusOK, "")
		}
		span.End()
	}()
	if resume {
		reply, err := c.pendingReply(ctx, state.SessionID, runtime.resume)
		if err != nil {
			return nil, err
		}
		return runtime.Resume(ctx, reply)
	}
	if err := c.replies.DeleteResumeInputs(ctx, state.SessionID, runtime.RunID()); err != nil {
		return nil, err
	}
	return runtime.Respond(ctx, input)
}

func (c *Core) bindBudget(ctx context.Context, taskRuntime *turnContext, setup *taskRunSetup) error {
	saved, taskOptions := setup.saved, setup.taskOptions
	sessionID := saved.ID
	budgetID := taskOptions.ExecutionID
	if link := saved.Delegation; link != nil {
		if root, ok := c.runningTask(link.RootSessionID); !ok || root.ExecutionID != link.RootExecutionID {
			return errors.New("subagent root execution is not running")
		}
		budgetID = link.RootExecutionID
	} else if err := c.budgets.SetExecutionTokenBudget(ctx, sessionID, taskOptions.ExecutionID, taskOptions.Execution.TokenBudget); err != nil {
		return err
	}
	taskRuntime.requester.reserve = func(ctx context.Context, input, output int64) (storage.TokenReservation, bool, error) {
		return c.budgets.ReserveExecutionTokens(ctx, budgetID, input, output)
	}
	return nil
}
