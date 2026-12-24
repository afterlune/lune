package core

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/storage"
)

var errExecutionInterrupted = errors.New("execution interrupted")

func (c *Core) interruptExecution(ctx context.Context, sessionID, executionID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.mu.Lock()
	if x := c.tasks.executions[executionID]; x != nil && x.finishing {
		state := c.tasks.bySession[sessionID]
		accepted := state.ExecutionID == executionID && x.interrupted
		c.mu.Unlock()
		return accepted, nil
	}
	if state, ok := c.tasks.bySession[sessionID]; ok && state.ExecutionID == executionID {
		if state.Status != TaskRunning {
			c.mu.Unlock()
			return false, nil
		}
		cancel := c.tasks.execution(executionID).cancel
		if cancel != nil {
			c.tasks.execution(executionID).interrupted = true
		}
		c.mu.Unlock()
		if cancel != nil {
			cancel()
			return true, nil
		}
		return false, nil
	}
	queued, found, err := c.sessions.QueuedTurnByExecutionID(ctx, sessionID, executionID)
	if err != nil || !found {
		c.mu.Unlock()
		return false, err
	}
	if queued.Status == storage.QueuedTurnActive {
		return c.interruptClaimedLocked(ctx, sessionID, executionID)
	}
	if queued.Status != storage.QueuedTurnQueued {
		c.mu.Unlock()
		return false, nil
	}
	c.tasks.execution(executionID).interrupted = true
	c.mu.Unlock()
	event := Event{Kind: EventTaskFinished, SessionID: sessionID, QueueID: queued.QueueID, ExecutionID: executionID, Status: TaskCancelled, Err: "interrupted before the turn started"}
	_, deleted, err := c.sessions.CancelQueuedTurn(ctx, sessionID, executionID, string(TaskCancelled), func(storage.QueuedTurn) json.RawMessage {
		return mustMarshalEvent(event)
	})
	if err == nil && deleted {
		c.mu.Lock()
		c.tasks.clearInterrupt(executionID)
		c.mu.Unlock()
		c.eventHub(sessionID).notifyDurable()
		c.resolveTurnWaiter(executionID, turnResult{err: context.Canceled})
		return true, nil
	}
	c.mu.Lock()
	state, running := c.tasks.bySession[sessionID]
	if running && state.ExecutionID == executionID && state.Status == TaskRunning {
		cancel := c.tasks.execution(executionID).cancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
			return true, nil
		}
		return false, nil
	}
	current, exists, lookupErr := c.sessions.QueuedTurnByExecutionID(ctx, sessionID, executionID)
	if lookupErr == nil && exists && current.Status == storage.QueuedTurnActive {
		return c.interruptClaimedLocked(ctx, sessionID, executionID)
	}
	c.tasks.clearInterrupt(executionID)
	c.mu.Unlock()
	return false, errors.Join(err, lookupErr)
}

// Called with mu held. A local worker may have claimed the row but not yet
// installed its cancellation function. Only that worker should retain a flag.
func (c *Core) interruptClaimedLocked(ctx context.Context, sessionID, executionID string) (bool, error) {
	local := c.sessionLocks[sessionID] != nil
	if local {
		c.tasks.execution(executionID).interrupted = true
	} else {
		c.tasks.clearInterrupt(executionID)
	}
	c.mu.Unlock()
	if local {
		return true, nil
	}
	return false, errors.New("interrupt requires the Core instance that owns the session")
}

// turnExecution owns the in-process state of a queued or running attempt.
// All access is serialized by Core.mu. Recovery reuses the durable execution
// ID but must never inherit a prior attempt's interrupt or completion signal.
type turnExecution struct {
	cancel                 context.CancelFunc
	done                   chan struct{}
	waiter                 chan turnResult
	interrupted, finishing bool
}

func (t *taskTracker) execution(id string) *turnExecution {
	if t.executions == nil {
		t.executions = make(map[string]*turnExecution)
	}
	if t.executions[id] == nil {
		t.executions[id] = &turnExecution{}
	}
	return t.executions[id]
}

func (t *taskTracker) runDone(id string) <-chan struct{} {
	if x := t.executions[id]; x != nil {
		return x.done
	}
	return nil
}

func (t *taskTracker) clearInterrupt(id string) {
	if x := t.executions[id]; x != nil && !x.finishing {
		x.interrupted = false
		if x.done == nil && x.waiter == nil && x.cancel == nil {
			delete(t.executions, id)
		}
	}
}

func (c *Core) interruptRequested(id string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	x := c.tasks.executions[id]
	return x != nil && x.interrupted
}

// beginTaskFinish makes the result immutable with respect to new interrupt
// requests. An interrupt accepted after run() has returned could otherwise
// make the host render cancellation while the queue commits a paused task.
func (c *Core) beginTaskFinish(executionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	x := c.tasks.execution(executionID)
	x.finishing = true
	return x.interrupted
}

func (c *Core) discardPaused(ctx context.Context, sessionID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return false, errors.New("core is closed")
	}
	if c.tasks.running(sessionID) {
		return false, errors.New("cannot discard a task while another task is running")
	}
	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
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
	// The session transaction is the point of no return. Until it commits
	// leave the checkpoint, pending inputs and tool receipts recoverable.
	if paused != nil {
		var retained runOutcome
		if err := c.retainTurnInputs(ctx, *paused, &retained); err != nil {
			return false, err
		}
		event := Event{Kind: EventTaskDiscarded, SessionID: sessionID, QueueID: paused.QueueID, ExecutionID: paused.ExecutionID, Status: TaskDiscarded}
		if _, err := c.sessions.CompleteQueuedTurn(ctx, sessionID, paused.QueueID, paused.ExecutionID, string(TaskDiscarded), nil, retained.History, retained.ModelContext, retained.ContextKey, mustMarshalEvent(event), retained.AgentContext); err != nil {
			return false, err
		}
		c.notifyEventHub(sessionID)
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
	defer cancel()
	cleanupErr := c.cleanupDiscardedRun(cleanupCtx, sessionID, discardedExecutionID)
	if cleanupErr != nil && paused == nil {
		return false, cleanupErr
	}

	if paused == nil {
		event := Event{Kind: EventTaskDiscarded, SessionID: sessionID, Status: TaskIdle}
		if _, err := c.sessions.AppendRuntimeEvent(ctx, sessionID, mustMarshalEvent(event)); err != nil {
			return true, err
		}
		c.notifyEventHub(sessionID)
	}
	for _, cancelledApproval := range pendingApprovals {
		c.emitWithContext(ctx, Event{
			Kind:        EventApprovalCancelled,
			SessionID:   sessionID,
			ExecutionID: cancelledApproval.ExecutionID,
			ApprovalID:  cancelledApproval.ID,
		})
	}
	if state, ok := c.tasks.bySession[sessionID]; ok && state.Status == TaskPaused {
		state.Status, state.QueueID = TaskIdle, ""
		c.tasks.bySession[sessionID] = state

	}
	return true, cleanupErr
}

// Delete the checkpoint last. If cleanup fails the terminal result is the
// durable receipt that tells recovery to retry cleanup instead of resuming.
func (c *Core) cleanupDiscardedRun(ctx context.Context, sessionID, executionID string) error {
	if err := c.cleanupChildren(ctx, sessionID); err != nil {
		return err
	}
	parentID := c.checkpoints.CheckpointID(sessionID)
	if err := c.sessions.DeleteToolInvocationsForSession(ctx, sessionID); err != nil {
		return err
	}
	if err := c.sessions.DeleteResumeInputs(ctx, sessionID, parentID); err != nil {
		return err
	}
	if executionID != "" {
		if err := c.sessions.DeleteExecutionTokenBudget(ctx, executionID); err != nil {
			return err
		}
	}
	if err := c.checkpoints.Delete(ctx, parentID); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	return nil
}

func (c *Core) waitForTurn(ctx context.Context, runtime *SessionRuntime, executionID string, waiter <-chan turnResult) (TaskResult, error) {
	if waiter == nil {
		return TaskResult{}, errors.New("turn completion channel is unavailable")
	}
	select {
	case result := <-waiter:
		stored, err := runtime.WaitTurn(context.Background(), executionID)
		if err != nil {
			return TaskResult{}, errors.Join(result.err, err)
		}
		return stored, result.err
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
		result := <-waiter
		stored, storedErr := runtime.WaitTurn(context.Background(), executionID)
		if storedErr != nil {
			return TaskResult{}, errors.Join(result.err, storedErr)
		}
		if result.err != nil {
			return stored, result.err
		}
		return stored, ctx.Err()
	}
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
	cursor, err := c.sessions.LatestRuntimeEventCursor(ctx, request.SessionID)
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
	submission, waiter, err := c.submitTurn(ctx, request.SessionID, TurnRequest{
		Input: request.Input, Model: request.Model, MaxToolRounds: request.MaxToolRounds,
		Execution: request.Execution, Extensions: cloneRawJSONMap(request.Extensions),
		PermissionLimit: request.PermissionLimit, NoInteractiveDecisions: request.NoInteractiveDecisions, ResponseText: request.ResponseText,
	}, submitOptions{mode: StartIfIdle, wait: true})
	if err != nil {
		return TaskResult{}, err
	}
	c.scheduleQueueDrain(request.SessionID)
	return c.waitForTurn(ctx, runtime, submission.ExecutionID, waiter)
}
