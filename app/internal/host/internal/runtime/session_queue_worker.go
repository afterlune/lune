package runtime

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) scheduleQueueDrain(sessionID string) {
	c.mu.Lock()
	if c.closed || c.closing || c.queueDraining[sessionID] {
		c.mu.Unlock()
		return
	}
	if entry := c.sessionLocks[sessionID]; entry != nil && sessionLeaseLost(entry.lock) {
		c.mu.Unlock()
		return
	}
	c.eventHub(sessionID).setDrainError(nil)
	c.queueDraining[sessionID] = true
	c.queueDrainWG.Add(1)
	c.mu.Unlock()
	go c.drainQueue(sessionID)
}

func (c *Core) drainQueue(sessionID string) (drainErr error) {
	defer c.queueDrainWG.Done()
	owned := false
	defer func() {
		c.mu.Lock()
		if hub := c.existingEventHub(sessionID); hub != nil {
			hub.setDrainError(drainErr)
		}
		if c.preserveOnClose && drainErr != nil {
			c.shutdownDrainErr = errors.Join(c.shutdownDrainErr, drainErr)
		}
		delete(c.queueDraining, sessionID)
		closed := c.closed || c.closing
		c.mu.Unlock()
		if closed {
			return
		}
		if err := c.releasePendingSessionLock(sessionID); err != nil {
			c.logger.Warn("release idle session lock", "session_id", sessionID, "error", err)
		}
		if !owned || drainErr != nil {
			return
		}
		if state, ok := c.StateForSession(sessionID); ok && state.Status == TaskRunning {
			return
		}
		queued, err := c.sessions.QueuedTurns(context.Background(), sessionID)
		if err != nil {
			return
		}
		for _, item := range queued {
			if item.Status == storage.QueuedTurnPaused {
				if ready, err := c.hasAnsweredApproval(context.Background(), sessionID); err == nil && ready {
					c.scheduleQueueDrain(sessionID)
				}
				return
			}
			if item.Status == storage.QueuedTurnActive {
				if state, ok := c.StateForSession(sessionID); ok && state.Status == TaskRunning {
					return
				}
				// The drain exited while this turn was still marked active but
				// no run owns it (for example a paused checkpoint could not be
				// persisted). A fresh drain reconciles active rows before
				// claiming work, so reschedule instead of leaving it orphaned.
				c.scheduleQueueDrain(sessionID)
				return
			}
			if item.Status == storage.QueuedTurnQueued {
				c.scheduleQueueDrain(sessionID)
				return
			}
		}
	}()
	c.mu.RLock()
	leaseLost := false
	if entry := c.sessionLocks[sessionID]; entry != nil {
		leaseLost = sessionLeaseLost(entry.lock)
	}
	c.mu.RUnlock()
	if leaseLost {
		return storage.ErrLeaseLost
	}
	err := c.withSessionLock(sessionID, func() error {
		owned = true
		ctx, cancel := bindExecutionLease(context.Background(), c.sessionLease(sessionID))
		defer cancel()
		if err := ctx.Err(); err != nil {
			return storage.ErrLeaseLost
		}
		return c.drainOwnedQueue(ctx, sessionID)
	})
	// A scheduled drain can reach the session lock after shutdown closes admission.
	if !owned && (errors.Is(err, ErrSessionInUse) || errors.Is(err, errCoreClosed)) {
		return nil
	}
	return err
}

func (c *Core) drainOwnedQueue(ctx context.Context, sessionID string) (drainErr error) {
	saved, err := c.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return err
	}
	if err := c.reconcileQueuedTurns(ctx, sessionID); err != nil {
		c.logger.Warn("reconcile queued turns before draining", "error", err)
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.RLock()
		closed := c.closed || c.closing
		c.mu.RUnlock()
		if closed {
			return
		}
		if state, ok := c.StateForSession(sessionID); ok && state.Status == TaskRunning {
			return
		}
		pending, found, err := c.pendingState(ctx, sessionID)
		if err != nil {
			c.logger.Warn("inspect checkpoint before queued turn", "error", err)
			return err
		}
		if found {
			if err := c.enqueueAnsweredApproval(ctx, sessionID); err != nil {
				return err
			}
			queued, listErr := c.sessions.QueuedTurns(ctx, sessionID)
			if listErr != nil {
				return listErr
			}
			if len(queued) == 0 || queued[0].ExecutionID != pending.ExecutionID {
				return
			}
			request, decodeErr := decodeStoredTurnRequest(queued[0].Request)
			if decodeErr != nil || !request.Resume {
				return
			}
		}
		c.queueMutationMu.Lock()
		c.mu.RLock()
		if c.closed || c.closing || c.sessionIsRunningLocked(sessionID) {
			c.mu.RUnlock()
			c.queueMutationMu.Unlock()
			return nil
		}
		queued, claimed, err := c.sessions.ClaimNextQueuedTurn(ctx, sessionID)
		c.mu.RUnlock()
		c.queueMutationMu.Unlock()
		if err != nil {
			c.logger.Warn("claim queued turn", "error", err)
			return err
		}
		if !claimed {
			return
		}
		c.mu.RLock()
		closing := c.closed || c.closing
		c.mu.RUnlock()
		if closing {
			c.resolveTurnWaiter(queued.ExecutionID, turnResult{err: errors.New("core is closing")})
			return c.sessions.SetQueuedTurnStatus(ctx, sessionID, queued.QueueID, storage.QueuedTurnQueued)
		}
		request, decodeErr := decodeStoredTurnRequest(queued.Request)
		if decodeErr != nil {
			if persistErr := c.failQueuedTurn(ctx, queued, decodeErr); persistErr != nil {
				return persistErr
			}
			continue
		}
		input, err := model.NewResponseInput(request.Input)
		if err != nil {
			if persistErr := c.failQueuedTurn(ctx, queued, err); persistErr != nil {
				return persistErr
			}
			continue
		}
		runDone := make(chan struct{})
		c.mu.Lock()
		x := c.executionLocked(queued.ExecutionID)
		x.done = runDone
		waiter := x.waiter
		x.waiter = nil
		c.mu.Unlock()
		outcome := c.run(ctx, sessionID, request.MaxToolRounds, request.Model, request.Execution, request.ExecutionOverride, request.PermissionOverride, request.PermissionLimit, request.Extensions, request.NoInteractiveDecisions, request.ResponseText, request.Resume, input, queued.QueueID, queued.ExecutionID)
		interrupted := c.beginTaskFinish(queued.ExecutionID)
		if interrupted {
			outcome.Status = TaskCancelled
			outcome.Response = nil
		}
		c.mu.RLock()
		closing = c.closed || c.closing
		preserve := c.preserveOnClose
		c.mu.RUnlock()
		var persistErr error
		if preserve && !interrupted && (len(outcome.History) == 0 || outcome.Status == TaskPaused) {
			persistErr = c.preserveStoppedTurn(ctx, queued, outcome)
		} else if closing && !preserve && len(outcome.History) == 0 {
			persistErr = c.sessions.SetQueuedTurnStatus(ctx, sessionID, queued.QueueID, storage.QueuedTurnQueued)
		} else {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			persistErr = c.commitRunOutcome(persistCtx, queued, outcome)
			cancel()
		}
		c.mu.Lock()
		if x.waiter == nil {
			delete(c.executions, queued.ExecutionID)
		} else {
			// Recovery may already have queued another attempt under this ID.
			c.executions[queued.ExecutionID] = &turnExecution{waiter: x.waiter}
		}
		close(runDone)
		c.mu.Unlock()
		c.notifyEventHub(sessionID)
		if persistErr != nil {
			c.rememberQueuedTaskStatus(sessionID, queued.ExecutionID, queued.QueueID, TaskFailed)
			c.logger.Warn("commit execution outcome", "execution_id", queued.ExecutionID, "error", persistErr)
			sendTurnResult(waiter, turnResult{err: persistErr})
			return persistErr
		}
		if closing {
			sendTurnResult(waiter, turnResult{err: errors.New("core is closing")})
			return
		}
		resultErr := outcome.Err
		if interrupted {
			resultErr = context.Canceled
		}
		sendTurnResult(waiter, turnResult{response: outcome.Response, err: resultErr})
		if outcome.Status == TaskPaused {

			return
		}
	}
}

func (c *Core) preserveStoppedTurn(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) error {
	completed, _, err := c.completeQueuedTurnFromCheckpoint(ctx, queued)
	if err != nil {
		return err
	}
	if completed {
		return nil
	}
	pending, found, err := c.pendingState(ctx, queued.SessionID)
	if err != nil {
		return err
	}
	if found && pending.ExecutionID == queued.ExecutionID {
		outcome.Status = TaskPaused
		return c.commitRunOutcome(ctx, queued, outcome)
	}
	// No matching checkpoint was created. A newly started loop persists its
	// initial checkpoint before executing callbacks.
	return c.sessions.SetQueuedTurnStatus(ctx, queued.SessionID, queued.QueueID, storage.QueuedTurnQueued)
}

func (c *Core) failQueuedTurn(ctx context.Context, queued storage.QueuedTurn, err error) error {
	if err == nil {
		err = errors.New("queued task failed without an error")
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: TaskFailed, Err: errorString(err)}
	if _, persistErr := c.sessions.CompleteQueuedTurn(ctx, queued.SessionID, queued.QueueID, queued.ExecutionID, string(TaskFailed), nil, nil, nil, "", mustMarshalEvent(event), nil); persistErr != nil {
		c.logger.Warn("finish rejected queued turn", "error", persistErr)
		c.resolveTurnWaiter(queued.ExecutionID, turnResult{err: errors.Join(err, persistErr)})
		return persistErr
	} else {
		c.notifyEventHub(queued.SessionID)
		if err := c.cleanupTerminalChildren(ctx, queued.SessionID); err != nil {
			c.logger.Warn("delete failed turn children", "error", err)
		}
		if cleanupErr := c.sessions.DeleteExecutionTokenBudget(context.WithoutCancel(ctx), queued.ExecutionID); cleanupErr != nil {
			c.logger.Warn("delete failed execution token budget", "error", cleanupErr)
		}
	}
	c.resolveTurnWaiter(queued.ExecutionID, turnResult{err: err})
	return nil
}

func (c *Core) resolveTurnWaiter(executionID string, result turnResult) {
	c.mu.Lock()
	waiter := c.takeWaiterLocked(executionID)
	c.mu.Unlock()
	sendTurnResult(waiter, result)
}

func (c *Core) takeWaiterLocked(id string) chan turnResult {
	x := c.executions[id]
	if x == nil {
		return nil
	}
	w := x.waiter
	x.waiter = nil
	if x.done == nil && x.cancel == nil {
		delete(c.executions, id)
	}
	return w
}

func sendTurnResult(waiter chan turnResult, result turnResult) {
	if waiter != nil {
		waiter <- result
	}
}
