package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// State reports current work. Idle sessions have no execution ID. Use
// GetTurnResult to inspect the outcome of a particular execution.
func (r *SessionRuntime) State(ctx context.Context) (RuntimeState, error) {
	view, err := r.ControlView(ctx)
	return view.State, err
}

// PauseRunning stops only the current attempt, leaving its checkpoint
// available for recovery. A completed or superseded attempt wins the race.
func (r *SessionRuntime) PauseRunning(ctx context.Context, executionID string) (bool, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return false, errors.New("session and active execution ID required")
	}
	c := r.core
	leave, err := c.queue.inboxes.enter(ctx, r.sessionID)
	if err != nil {
		return false, err
	}
	defer leave()
	cp, ok, err := c.checkpoints.pendingSummary(ctx, r.sessionID)
	if err != nil || !ok || cp.State.ExecutionID != executionID {
		return false, err
	}
	c.mu.RLock()
	state, live := c.tasks.state(r.sessionID)
	var cancel context.CancelFunc
	if live && state.ExecutionID == executionID && state.QueueID != "" {
		x := c.tasks.byID[r.sessionID].executions[executionID]
		if x != nil && !x.finishing && !x.interrupted {
			cancel = x.cancel
		}
	}
	c.mu.RUnlock()
	if cancel == nil {
		return false, nil
	}
	cancel()
	return true, nil
}

// Interrupt accepts a cancellation request; it does not wait for task cleanup.
func (r *SessionRuntime) Interrupt(ctx context.Context, executionID string) (bool, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return false, errors.New("session runtime, context, and execution id are required")
	}
	leave, lockErr := r.core.queue.inboxes.enter(ctx, r.sessionID)
	if lockErr != nil {
		return false, lockErr
	}
	accepted, err := r.core.interruptExecution(ctx, r.sessionID, executionID)
	leave()
	if errors.Is(err, errUnownedAttempt) {
		// A lease can outlive a worker. Reconcile the checkpoint without
		// starting the queue or waiting for an absent worker to acknowledge.
		return false, r.core.reconcileOwnedQueue(ctx, r.sessionID, true)
	}
	return accepted, err
}

func (r *SessionRuntime) Recover(ctx context.Context, options ...ExecutionOptions) (TurnSubmission, error) {
	if r == nil || r.core == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	submission, _, err := r.core.recoverSession(ctx, r.sessionID, recoveryOptions{execution: options})
	return submission, err
}

// RecoverWithPermissionLimit resumes a paused task without exceeding the
// permission ceiling imposed by the current host. The limit is persisted with
// the queued recovery so the queue worker cannot lose it between admission
// and execution.
func (r *SessionRuntime) RecoverWithPermissionLimit(ctx context.Context, limit PermissionMode, options ...ExecutionOptions) (TurnSubmission, error) {
	if r == nil || r.core == nil || ctx == nil {
		return TurnSubmission{}, errors.New("session runtime and context are required")
	}
	if err := r.core.validatePermissionOverride(string(limit)); err != nil || limit == "" {
		return TurnSubmission{}, errors.New("a valid permission limit is required")
	}
	submission, _, err := r.core.recoverSession(ctx, r.sessionID, recoveryOptions{limit: limit, execution: options})
	return submission, err
}

// RecoverPending resumes a previously identified execution under the
// caller's limit. A model retry must address the exact advertised request.
// An empty modelRequestID permits resuming after a tool resolution only.
func (r *SessionRuntime) RecoverPending(ctx context.Context, executionID, modelRequestID string, limit PermissionMode) error {
	if r == nil || r.core == nil || ctx == nil || executionID == "" || limit == "" {
		return errors.New("runtime, execution and permission limit are required")
	}
	cp, err := r.core.checkpoints.summaryFor(ctx, r.sessionID)
	if err != nil {
		return err
	}
	if cp.State.ExecutionID != executionID {
		return storage.ErrCheckpointConflict
	}
	if modelRequestID != "" {
		if p, ok := checkpointModelRecovery(cp); !ok || p.CallID != modelRequestID {
			return storage.ErrCheckpointConflict
		}
	} else if cp.Wait != "" {
		return storage.ErrCheckpointConflict
	}
	// AdmitResume compares this same revision in its write transaction.
	_, _, err = r.core.recoverSession(ctx, r.sessionID, recoveryOptions{observed: &cp, limit: limit})
	return err
}

func (r *SessionRuntime) DiscardPaused(ctx context.Context) (bool, error) {
	if r == nil || r.core == nil || ctx == nil {
		return false, errors.New("session runtime and context are required")
	}
	deleted, err := r.core.discardPaused(ctx, r.sessionID)
	if deleted {
		if saved, getErr := r.core.sessionHeader(ctx, r.sessionID); getErr == nil && r.core.verifySessionWorkspaceIdentity(saved) == nil {
			r.core.scheduleQueueDrain(r.sessionID)
		}
	}
	return deleted, err
}

// ReactivatePausedOwner updates a workflow without answering its pending
// interaction. Both the original and the new permission ceiling apply.
func (r *SessionRuntime) ReactivatePausedOwner(ctx context.Context, q storage.QueuedTurn, limit PermissionMode, noInteractive bool, change storage.DocumentMutation) error {
	if r == nil || r.core == nil || ctx == nil || q.SessionID != r.sessionID || q.Status != storage.QueuedTurnPaused {
		return storage.ErrCheckpointConflict
	}
	c := r.core
	leave, err := c.queue.inboxes.enter(ctx, r.sessionID)
	if err != nil {
		return err
	}
	defer leave()
	req, err := decodeStoredTurnRequest(q.Request)
	if err != nil {
		return err
	}
	cap, err := c.restrictPermissions(limit, req.PermissionLimit, req.PermissionOverride)
	if err != nil {
		return err
	}
	req.PermissionLimit = string(cap)
	req.NoInteractiveDecisions = req.NoInteractiveDecisions || noInteractive
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := c.replies.AmendPausedTurn(ctx, q, raw, change); err != nil {
		return err
	}
	c.notifyEventHub(r.sessionID)
	return nil
}

// MutateTurnOwner serializes workflow control with approval and answer
// admission. Stop the affected executions only after releasing the inbox.
func (c *Core) MutateTurnOwner(ctx context.Context, sessionID string, change storage.DocumentMutation) error {
	return c.withSessionLock(sessionID, func() error {
		leave, err := c.queue.inboxes.enter(ctx, sessionID)
		if err != nil {
			return err
		}
		defer leave()
		_, _, err = c.documents.MutateDocument(ctx, sessionID, change.Namespace, change.Key, "", change.Mutate, change.Event)
		return err
	})
}
