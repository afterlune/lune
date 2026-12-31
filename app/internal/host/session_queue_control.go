package core

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

var errExecutionInterrupted = errors.New("execution interrupted")
var errUnownedAttempt = errors.New("active turn has no live worker")

// interruptExecution runs under the session inbox so a queued turn cannot
// become a live claim between the lookup and the cancellation transaction.
func (c *Core) interruptExecution(ctx context.Context, sessionID, executionID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	queued, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, executionID)
	c.mu.Lock()
	if c.tasks.byID[sessionID].finishing(executionID) {
		accepted := c.tasks.byID[sessionID].interrupted(executionID)
		c.mu.Unlock()
		return accepted, nil
	}
	if cancel, ok := c.tasks.interruptRunning(sessionID, executionID); ok {
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return true, nil
	}
	if err != nil || !found {
		c.mu.Unlock()
		return false, err
	}
	if queued.Status == storage.QueuedTurnActive {
		// A claim is registered before the attempt installs its cancel
		// function. Merely holding the session lease proves no such claim.
		defer c.mu.Unlock()
		if c.tasks.byID[sessionID].runDone(executionID) == nil {
			return false, errUnownedAttempt
		}
		c.tasks.byID[sessionID].requestInterrupt(executionID)
		return true, nil
	}
	c.mu.Unlock()
	if queued.Status != storage.QueuedTurnQueued {
		return false, nil
	}
	// A queued recovery is still backed by a live checkpoint. If its owner
	// has stopped it, keep the checkpoint and any unknown tool outcomes.
	request, err := decodeStoredTurnRequest(queued.Request)
	if err != nil {
		return false, err
	}
	if request.Resume {
		state, found, err := c.pendingState(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if !found || state.ExecutionID != executionID {
			return false, storage.ErrCheckpointConflict
		}
		// Cancel the request to resume, not the checkpoint it refers to.
		reason := c.extensions.checkTurn(ctx, sessionID, state.Extensions)
		if err := c.commitRunOutcome(ctx, queued, runOutcome{Status: TaskPaused, Err: reason}); err != nil {
			return false, err
		}
		c.resolveTurnWaiter(sessionID, executionID, errors.Join(ErrTaskPaused, reason))
		return true, nil
	}
	event := Event{Kind: EventTaskFinished, SessionID: sessionID, QueueID: queued.QueueID, ExecutionID: executionID, Status: TaskCancelled, Err: "interrupted before the turn started"}
	_, deleted, err := c.queue.store.CancelQueuedTurn(ctx, sessionID, executionID, string(TaskCancelled), func(storage.QueuedTurn) json.RawMessage {
		return mustMarshalEvent(event)
	})
	if err == nil && deleted {
		c.eventHub(sessionID).notifyDurable()
		c.resolveTurnWaiter(sessionID, executionID, context.Canceled)
	}
	return deleted, err
}

func (c *Core) interruptRequested(sessionID, id string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tasks.byID[sessionID].interrupted(id)
}

// beginTaskFinish makes the result immutable with respect to new interrupt
// requests. An interrupt accepted after run() has returned could otherwise
// make the host render cancellation while the queue commits a paused task.
func (c *Core) beginTaskFinish(sessionID, executionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tasks.byID[sessionID].beginFinish(executionID)
}

func (c *Core) discardPaused(ctx context.Context, sessionID string) (deleted bool, err error) {
	entry, err := c.retainSession(ctx, sessionID, false, false)
	if err != nil {
		return false, err
	}
	defer c.sessionOps.Done()
	defer func() {
		err = errors.Join(err, c.releaseReference(context.WithoutCancel(ctx), sessionID, false, nil))
	}()
	leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
	if lockErr != nil {
		return false, lockErr
	}
	defer leave()
	// Opening a session can start a recovery drain even for a paused row.
	// Hold the same transition lock through the receipt and child cleanup.
	if err := lockContext(ctx, &entry.transition); err != nil {
		return false, err
	}
	defer entry.transition.Unlock()
	if _, running, _ := c.sessionActivity(sessionID); running {
		return false, errors.New("cannot discard a task while another task is running")
	}
	queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return false, err
	}
	var paused *storage.QueuedTurn
	for i := range queued {
		if queued[i].Status == storage.QueuedTurnPaused {
			paused = &queued[i]
			break
		}
	}
	discardedExecutionID := ""
	if paused != nil {
		discardedExecutionID = paused.ExecutionID
	} else {
		// Recovery can already have requeued the paused row while the
		// in-memory task still says paused. Never tear down that checkpoint.
		pending, found, err := c.pendingState(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if !found {
			return false, nil
		}
		discardedExecutionID = pending.ExecutionID
		for _, item := range queued {
			if item.ExecutionID == discardedExecutionID || item.Status == storage.QueuedTurnActive {
				return false, ErrSessionBusy
			}
		}
	}
	pendingApprovals, err := c.checkpoints.PendingToolApprovals(ctx, sessionID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	turn := storage.TurnCompletion{SessionID: sessionID, ExecutionID: discardedExecutionID, Status: string(TaskDiscarded)}
	if paused != nil {
		var retained runOutcome
		if err := c.retainTurnInputs(ctx, *paused, &retained); err != nil {
			return false, err
		}
		turn.QueueID = paused.QueueID
		turn.Origins = retained.Origins
		turn.History, turn.ModelContext, turn.ContextKey, turn.AgentContext = retained.History, retained.ModelContext, retained.ContextKey, retained.AgentContext
	}
	cp, err := c.checkpoints.summaryFor(ctx, sessionID)
	if err != nil && (paused == nil || !errors.Is(err, storage.ErrNotFound)) {
		return false, err
	}
	if err == nil && (cp.Completed || cp.State.ExecutionID != discardedExecutionID) {
		return false, storage.ErrCheckpointConflict
	}
	if paused == nil {
		turn.RunID, turn.Revision = cp.State.RunID, cp.Revision
	}
	turn.Event = mustMarshalEvent(Event{Kind: EventTaskDiscarded, SessionID: sessionID, QueueID: turn.QueueID, ExecutionID: discardedExecutionID, Status: TaskDiscarded})
	outcome := runOutcome{Status: TaskDiscarded, extensions: cp.State.Extensions, permissionMode: cp.State.PermissionOverride, noInteractive: cp.State.NoInteractiveDecisions}
	err = c.queue.complete(ctx, turn, outcome, c.prepareFollowUp)
	if err != nil {
		return false, err
	}
	c.cancelRecoveryTimer(sessionID)
	c.notifyEventHub(sessionID)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	cleanupErr := c.cleanupTerminalRun(cleanupCtx, sessionID, discardedExecutionID)
	for _, cancelledApproval := range pendingApprovals {
		c.emitWithContext(ctx, Event{
			Kind:        EventApprovalCancelled,
			SessionID:   sessionID,
			ExecutionID: cancelledApproval.ExecutionID,
			ApprovalID:  cancelledApproval.ID,
		})
	}
	return true, cleanupErr
}

func (c *Core) waitForTurn(ctx context.Context, runtime *SessionRuntime, executionID string, waiter <-chan error) (TaskResult, error) {
	if waiter == nil {
		return TaskResult{}, errors.New("turn completion channel is unavailable")
	}
	var resultErr, cancelErr error
	select {
	case resultErr = <-waiter:
	case <-ctx.Done():
		// Shutdown cancels every active task independently. Turning that signal
		// into an explicit interrupt would discard the child's checkpoint.
		c.mu.RLock()
		preserving := c.preserveOnClose
		c.mu.RUnlock()
		if preserving {
			return TaskResult{}, ctx.Err()
		}
		runtime.Interrupt(context.WithoutCancel(ctx), executionID)
		resultErr = <-waiter
		cancelErr = ctx.Err()
	}
	// A failed drain can leave accepted work queued. Do not schedule a
	// second attempt by waiting again after the worker reported failure.
	if resultErr != nil {
		stored, _, err := runtime.GetTurnResult(context.Background(), executionID)
		return stored, errors.Join(resultErr, err)
	}
	waitCtx := context.Background()
	if c.durableRecovery && cancelErr == nil {
		waitCtx = ctx
	}
	stored, err := runtime.WaitTurn(waitCtx, executionID)
	if err != nil && ctx.Err() != nil && c.durableRecovery {
		_ = c.pauseRecovery(context.WithoutCancel(ctx), runtime.sessionID, executionID)
	}
	if err != nil {
		return stored, err
	}
	return stored, cancelErr
}

func (c *Core) runSynchronous(ctx context.Context, request TaskRequest) (TaskResult, error) {
	if len(request.Input.Raw) == 0 || !json.Valid(request.Input.Raw) {
		return TaskResult{}, errors.New("task input must be valid JSON")
	}
	input, err := modelruntime.NewResponseInput(request.Input.Raw)
	if err != nil {
		return TaskResult{}, err
	}
	if err := modelruntime.ValidateInputAttachments(input, c.resolvedAttachmentLimits()); err != nil {
		return TaskResult{}, err
	}
	runtime, err := c.OpenSessionRuntime(ctx, request.SessionID)
	if err != nil {
		return TaskResult{}, err
	}
	defer runtime.Close(context.Background())
	cursor, err := c.events.LatestRuntimeEventCursor(ctx, request.SessionID)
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
	submission, waiter, err := c.submitTurn(ctx, request.SessionID, TurnRequest{
		Input: request.Input, Model: request.Model, MaxToolRounds: request.MaxToolRounds,
		Execution: request.Execution, Extensions: cloneRawJSONMap(request.Extensions),
		PermissionLimit: request.PermissionLimit, NoInteractiveDecisions: request.NoInteractiveDecisions, ResponseText: request.ResponseText,
	}, submitOptions{mode: StartIfIdle, wait: true})
	if err != nil {
		return TaskResult{}, err
	}
	return c.waitForTurn(ctx, runtime, submission.ExecutionID, waiter)
}
