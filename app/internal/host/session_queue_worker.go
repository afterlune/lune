package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// A cleanup failure stops this drain but never changes a durable receipt.
type executionCleanupError struct {
	executionID string
	cause       error
}

func (e *executionCleanupError) Error() string {
	return fmt.Sprintf("clean up execution %s: %v", e.executionID, e.cause)
}
func (e *executionCleanupError) Unwrap() error { return e.cause }

// Drain ownership changes under Core.mu. The worker stays counted until
// lease release and rescheduling have finished outside the lock.
func (q *sessionQueue) workerDone()                    { q.workers.Done() }
func (q *sessionQueue) wait(ctx context.Context) error { return waitContext(ctx, &q.workers) }

func (c *Core) scheduleQueueDrain(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startQueueDrainLocked(sessionID)
}

func (c *Core) startQueueDrainLocked(sessionID string) {
	if c.closed || c.closing || c.tasks.isDraining(sessionID) {
		return
	}
	c.tasks.ensure(sessionID).draining = true
	c.queue.workers.Add(1)
	c.tasks.byID[sessionID].eventHub().setDrainError(nil)
	go c.drainQueue(sessionID)
}

func (c *Core) drainQueue(sessionID string) (drainErr error) {
	defer c.queue.workerDone()
	owned := false
	defer func() {
		c.mu.Lock()
		owner := c.tasks.byID[sessionID]
		// A failed takeover or claim has no attempt to wake synchronous
		// callers. The durable queue remains intact for explicit recovery.
		var waiting []chan error
		if drainErr != nil {
			waiting = owner.takeAllWaiters()
		}
		if hub := owner.hub; hub != nil {
			hub.setDrainError(drainErr)
		}
		if c.preserveOnClose && drainErr != nil {
			c.shutdownDrainErr = errors.Join(c.shutdownDrainErr, drainErr)
		}
		// A failed drain cannot service the alarm that woke it. Keep the
		// checkpoint for the next owner without pinning a detached host.
		if !owned || drainErr != nil {
			c.cancelRecoveryTimerLocked(sessionID)
		}
		owner.draining = false
		closed := c.closed || c.closing
		c.mu.Unlock()
		for _, w := range waiting {
			notifyTurnWaiter(w, drainErr)
		}
		if closed {
			return
		}
		if err := c.releasePendingSessionLock(sessionID); err != nil {
			c.logger.Warn("release idle session lock", "session_id", sessionID, "error", err)
		}
		if !owned || drainErr != nil {
			return
		}
		if c.IsSessionRunning(sessionID) {
			return
		}
		queued, err := c.queue.store.QueuedTurns(context.Background(), sessionID)
		if err != nil {
			return
		}
		for _, item := range queued {
			if item.Status == storage.QueuedTurnPaused {
				c.scheduleRecovery(item)
				return
			}
			if item.Status == storage.QueuedTurnActive {
				if c.IsSessionRunning(sessionID) {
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
	saved, err := c.sessionHeader(ctx, sessionID)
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
		if c.IsSessionRunning(sessionID) {
			return
		}
		pending, found, err := c.pendingState(ctx, sessionID)
		if err != nil {
			c.logger.Warn("inspect checkpoint before queued turn", "error", err)
			return err
		}
		if found {
			queued, listErr := c.queue.store.QueuedTurns(ctx, sessionID)
			if listErr != nil {
				return listErr
			}
			if len(queued) == 0 || queued[0].ExecutionID != pending.ExecutionID {
				return
			}
			request, decodeErr := decodeStoredTurnRequest(queued[0].Request)
			if decodeErr == nil && c.durableRecovery && queued[0].Status == storage.QueuedTurnPaused && c.retryDue(sessionID, request.RetryAt) {
				resumeCtx := ctx
				if link := saved.Delegation; link != nil {
					parent, ok := c.runningTask(link.ParentSessionID)
					if !ok || parent.ExecutionID != link.ParentExecutionID || link.ExecutionID != pending.ExecutionID {
						return c.pauseRecovery(ctx, sessionID, pending.ExecutionID)
					}
					resumeCtx = context.WithValue(ctx, childKey{}, *link)
				}
				_, _, err := c.recoverSession(resumeCtx, sessionID, recoveryOptions{automatic: true})
				if err != nil {
					if errors.Is(err, storage.ErrCheckpointConflict) || errors.Is(err, ErrSessionBusy) {
						return nil
					}
					c.logger.Warn("automatic recovery blocked", "session_id", sessionID)
					return c.pauseRecovery(ctx, sessionID, pending.ExecutionID)
				}
				continue
			}
			if decodeErr != nil || !request.Resume {
				return
			}
		}
		leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
		if lockErr != nil {
			return lockErr
		}
		c.mu.RLock()
		unavailable := c.closed || c.closing || c.tasks.running(sessionID)
		c.mu.RUnlock()
		if unavailable {
			leave()
			return nil
		}
		if err := c.requireSettledCompaction(ctx, sessionID); err != nil {
			leave()
			return err
		}
		// The inbox excludes competing claims and interrupts. The worker
		// holds the session lease and shutdown joins it even during store I/O.
		queued, claimed, err := c.queue.store.ClaimNextQueuedTurn(ctx, sessionID)
		c.mu.Lock()
		var waiter chan error
		if err == nil && claimed {
			waiter = c.tasks.byID[sessionID].beginAttempt(queued.ExecutionID)
		}
		entry := c.tasks.lease(sessionID)
		c.mu.Unlock()
		leave()
		if err != nil {
			c.logger.Warn("claim queued turn", "error", err)
			return err
		}
		if !claimed {
			return
		}
		outcome := c.runClaimedTurn(ctx, queued)
		// Cancellation either interrupts this attempt before its outcome is
		// frozen, or observes its durable receipt and any queued continuation.
		entry.transition.Lock()
		hasSnapshot := outcome.Status == TaskPaused || outcome.conversation != nil || len(outcome.History) != 0
		interrupted := c.beginTaskFinish(sessionID, queued.ExecutionID)
		if interrupted && !outcome.rejected {
			outcome.Status = TaskCancelled
			outcome.Response = nil
		}
		c.mu.RLock()
		closing := c.closed || c.closing
		preserve := c.preserveOnClose
		c.mu.RUnlock()
		var persistErr error
		cleanupErr := outcome.cleanupErr
		committed := false
		if preserve && !interrupted && (!hasSnapshot || outcome.Status == TaskPaused) {
			committed, persistErr = c.preserveStoppedTurn(ctx, queued, &outcome)
		} else if closing && !preserve && !hasSnapshot {
			persistErr = c.queue.store.SetQueuedTurnStatus(ctx, sessionID, queued.QueueID, storage.QueuedTurnQueued)
		} else {
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			persistErr = c.commitRunOutcome(persistCtx, queued, outcome)
			committed = persistErr == nil
			if persistErr == nil && storage.IsTerminal(string(outcome.Status)) {
				cleanupErr = errors.Join(cleanupErr, c.cleanupTerminalRun(persistCtx, sessionID, queued.ExecutionID))
			}
			cancel()
		}
		if !committed {
			// A failed commit or shutdown requeue leaves only durable work.
			c.releaseClaim(sessionID, c.claimedTask(queued).TaskID)
		}
		entry.transition.Unlock()
		if committed {
			c.notifyCommitted(ctx, queued, outcome)
		}
		if cleanupErr != nil {
			cleanupErr = &executionCleanupError{queued.ExecutionID, cleanupErr}
			// WaitTurn may already see the receipt. Publish the operational
			// failure before releasing the attempt and waking any joiners.
			c.eventHub(sessionID).setDrainError(cleanupErr)
		}
		c.mu.Lock()
		c.tasks.byID[sessionID].releaseAttempt(queued.ExecutionID)
		c.mu.Unlock()
		c.notifyEventHub(sessionID)
		resultErr := outcome.Err
		switch {
		case persistErr != nil:
			resultErr = persistErr
			c.logger.Warn("commit execution outcome", "execution_id", queued.ExecutionID, "error", persistErr)
		case closing:
			resultErr = errors.New("core is closing")
		case interrupted:
			resultErr = context.Canceled
		}
		if cleanupErr != nil {
			resultErr = errors.Join(resultErr, cleanupErr)
		}
		if outcome.Status == TaskPaused && outcome.ModelFailure != nil && outcome.ModelFailure.Automatic && persistErr == nil && cleanupErr == nil && !closing {
			resultErr = nil
		}
		notifyTurnWaiter(waiter, resultErr)
		if persistErr != nil || cleanupErr != nil || closing {
			return errors.Join(persistErr, cleanupErr)
		}
		if outcome.Status == TaskPaused {
			return
		}
	}
}

func (c *Core) runClaimedTurn(ctx context.Context, queued storage.QueuedTurn) runOutcome {
	request, err := decodeStoredTurnRequest(queued.Request)
	if err != nil {
		return failedRun(err)
	}
	var input *model.ResponseInput
	if !request.Resume {
		input, err = modelruntime.NewResponseInput(request.Input)
		if err != nil {
			return failedRun(err)
		}
	}
	outcome := c.run(ctx, queued, request, input)
	if outcome.extensions == nil {
		outcome.extensions = request.Extensions
	}
	return outcome
}

func (c *Core) preserveStoppedTurn(ctx context.Context, queued storage.QueuedTurn, outcome *runOutcome) (bool, error) {
	cp, err := c.checkpoints.CheckpointForSession(ctx, queued.SessionID)
	if errors.Is(err, storage.ErrNotFound) {
		// Shutdown can preempt the initial checkpoint before any callback.
		return false, c.queue.store.SetQueuedTurnStatus(ctx, queued.SessionID, queued.QueueID, storage.QueuedTurnQueued)
	}
	if err != nil {
		return false, err
	}
	if cp.State.ExecutionID != queued.ExecutionID {
		return false, storage.ErrCheckpointConflict
	}
	if cp.Completed {
		*outcome, err = c.checkpoints.completedOutcome(queued.SessionID, cp.State, cp.Revision)
		if err != nil {
			return false, err
		}
	} else {
		outcome.Status = TaskPaused
	}
	err = c.commitRunOutcome(ctx, queued, *outcome)
	return err == nil, err
}

func (c *Core) failQueuedTurn(ctx context.Context, queued storage.QueuedTurn, err error) error {
	if err == nil {
		err = errors.New("queued task failed without an error")
	}
	if persistErr := c.commitQueuedTurn(ctx, queued, failedRun(err)); persistErr != nil {
		c.logger.Warn("finish rejected queued turn", "error", persistErr)
		c.resolveTurnWaiter(queued.SessionID, queued.ExecutionID, errors.Join(err, persistErr))
		return persistErr
	}
	c.resolveTurnWaiter(queued.SessionID, queued.ExecutionID, err)
	return c.cleanupTerminalRun(ctx, queued.SessionID, queued.ExecutionID)
}

func (c *Core) resolveTurnWaiter(sessionID, executionID string, result error) {
	c.mu.Lock()
	waiter := c.tasks.byID[sessionID].takeWaiter(executionID)
	c.mu.Unlock()
	notifyTurnWaiter(waiter, result)
}

func notifyTurnWaiter(waiter chan error, result error) {
	if waiter != nil {
		waiter <- result
	}
}
