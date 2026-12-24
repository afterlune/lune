package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// Drain ownership changes under Core.mu. The worker stays counted until
// lease release and rescheduling have finished outside the lock.
func (q *sessionQueue) isDraining(id string) bool      { return q.draining[id] }
func (q *sessionQueue) idle() bool                     { return len(q.draining) == 0 }
func (q *sessionQueue) release(id string)              { delete(q.draining, id) }
func (q *sessionQueue) workerDone()                    { q.workers.Done() }
func (q *sessionQueue) wait(ctx context.Context) error { return waitContext(ctx, &q.workers) }

func (q *sessionQueue) start(sessionID string) bool {
	if q.draining[sessionID] {
		return false
	}
	if q.draining == nil {
		q.draining = make(map[string]bool)
	}
	q.draining[sessionID] = true
	q.workers.Add(1)
	return true
}

func (c *Core) scheduleQueueDrain(sessionID string) {
	c.mu.Lock()
	if c.closed || c.closing || !c.queue.start(sessionID) {
		c.mu.Unlock()
		return
	}
	c.eventHub(sessionID).setDrainError(nil)

	c.mu.Unlock()
	go c.drainQueue(sessionID)
}

func (c *Core) drainQueue(sessionID string) (drainErr error) {
	defer c.queue.workerDone()
	owned := false
	defer func() {
		c.mu.Lock()
		if hub := c.existingEventHub(sessionID); hub != nil {
			hub.setDrainError(drainErr)
		}
		if c.preserveOnClose && drainErr != nil {
			c.shutdownDrainErr = errors.Join(c.shutdownDrainErr, drainErr)
		}
		c.queue.release(sessionID)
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
		queued, err := c.turns.QueuedTurns(context.Background(), sessionID)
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
	err := c.withSessionLock(sessionID, func() error {
		owned = true
		return c.drainOwnedQueue(context.Background(), sessionID)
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
	if err := c.reconcileOwnedQueue(ctx, sessionID, false); err != nil {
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
			queued, listErr := c.turns.QueuedTurns(ctx, sessionID)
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
		c.queue.mutation.Lock()
		c.mu.RLock()
		if c.closed || c.closing || c.tasks.running(sessionID) {
			c.mu.RUnlock()
			c.queue.mutation.Unlock()
			return nil
		}
		queued, claimed, err := c.turns.ClaimNextQueuedTurn(ctx, sessionID)
		c.mu.RUnlock()
		c.queue.mutation.Unlock()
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
			return c.turns.SetQueuedTurnStatus(ctx, sessionID, queued.QueueID, storage.QueuedTurnQueued)
		}
		request, decodeErr := decodeStoredTurnRequest(queued.Request)
		if decodeErr != nil {
			if persistErr := c.failQueuedTurn(ctx, queued, decodeErr); persistErr != nil {
				return persistErr
			}
			continue
		}
		input, err := modelruntime.NewResponseInput(request.Input)
		if err != nil {
			if persistErr := c.failQueuedTurn(ctx, queued, err); persistErr != nil {
				return persistErr
			}
			continue
		}
		c.mu.Lock()
		waiter := c.tasks.beginAttempt(queued.ExecutionID)
		c.mu.Unlock()
		outcome := c.run(ctx, queued, request, input)
		interrupted := c.beginTaskFinish(queued.ExecutionID)
		if interrupted {
			outcome.Status = TaskCancelled
			outcome.Response = nil
		}
		c.mu.RLock()
		closing = c.closed || c.closing
		preserve := c.preserveOnClose
		c.mu.RUnlock()
		var persistErr, cleanupErr error
		if preserve && !interrupted && (len(outcome.History) == 0 || outcome.Status == TaskPaused) {
			persistErr = c.preserveStoppedTurn(ctx, queued, outcome)
		} else if closing && !preserve && len(outcome.History) == 0 {
			persistErr = c.turns.SetQueuedTurnStatus(ctx, sessionID, queued.QueueID, storage.QueuedTurnQueued)
		} else {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			persistErr = c.commitRunOutcome(persistCtx, queued, outcome)
			if persistErr == nil && storage.IsTerminal(string(outcome.Status)) {
				cleanupErr = c.cleanupTerminalRun(persistCtx, sessionID, queued.ExecutionID)
			}
			cancel()
		}
		c.mu.Lock()
		c.tasks.releaseAttempt(queued.ExecutionID)
		c.mu.Unlock()
		c.notifyEventHub(sessionID)
		if persistErr != nil {
			// No terminal receipt was committed. Recovery still owns this turn.
			c.rememberQueuedTaskStatus(sessionID, queued.ExecutionID, queued.QueueID, TaskQueued)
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
		if cleanupErr != nil {
			return fmt.Errorf("clean up committed turn: %w", cleanupErr)
		}
		if outcome.Status == TaskPaused {
			return
		}
	}
}

func (c *Core) preserveStoppedTurn(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) error {
	cp, err := c.checkpoints.CheckpointForSession(ctx, queued.SessionID)
	if errors.Is(err, storage.ErrNotFound) {
		// Shutdown can preempt the initial checkpoint before any callback.
		return c.turns.SetQueuedTurnStatus(ctx, queued.SessionID, queued.QueueID, storage.QueuedTurnQueued)
	}
	if err != nil {
		return err
	}
	if cp.State.ExecutionID != queued.ExecutionID {
		return storage.ErrCheckpointConflict
	}
	if cp.Completed {
		return c.completeQueuedTurnFromCheckpoint(ctx, queued, cp.State)
	}
	outcome.Status = TaskPaused
	return c.commitRunOutcome(ctx, queued, outcome)
}

func (c *Core) failQueuedTurn(ctx context.Context, queued storage.QueuedTurn, err error) error {
	if err == nil {
		err = errors.New("queued task failed without an error")
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: TaskFailed, Err: errorString(err)}
	if _, persistErr := c.turns.CompleteQueuedTurn(ctx, storage.TurnCompletion{
		SessionID:   queued.SessionID,
		QueueID:     queued.QueueID,
		ExecutionID: queued.ExecutionID,
		Status:      string(TaskFailed),
		Event:       mustMarshalEvent(event),
	}); persistErr != nil {
		c.logger.Warn("finish rejected queued turn", "error", persistErr)
		c.resolveTurnWaiter(queued.ExecutionID, turnResult{err: errors.Join(err, persistErr)})
		return persistErr
	}
	c.rememberQueuedTaskStatus(queued.SessionID, queued.ExecutionID, queued.QueueID, TaskFailed)
	c.notifyEventHub(queued.SessionID)
	c.resolveTurnWaiter(queued.ExecutionID, turnResult{err: err})
	return c.cleanupTerminalRun(ctx, queued.SessionID, queued.ExecutionID)
}

func (c *Core) resolveTurnWaiter(executionID string, result turnResult) {
	c.mu.Lock()
	waiter := c.tasks.takeWaiter(executionID)
	c.mu.Unlock()
	sendTurnResult(waiter, result)
}

func sendTurnResult(waiter chan turnResult, result turnResult) {
	if waiter != nil {
		waiter <- result
	}
}
