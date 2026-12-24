package core

import (
	"context"
	"errors"
)

// State reports current work. Idle sessions have no execution ID. Use
// GetTurnResult to inspect the outcome of a particular execution.
func (r *SessionRuntime) State(ctx context.Context) (RuntimeState, error) {
	if r == nil || r.core == nil || ctx == nil {
		return RuntimeState{}, errors.New("session runtime and context are required")
	}
	queued, err := r.core.turns.QueuedTurns(ctx, r.sessionID)
	if err != nil {
		return RuntimeState{}, err
	}
	state, err := projectTask(ctx, r.sessionID, queued, r.core.StateForSession, r.core.checkpoints.taskCheckpoint)
	if err != nil {
		return RuntimeState{}, err
	}
	result := RuntimeState{Task: state}
	for _, item := range queued {
		result.Queue = append(result.Queue, QueuedTurnState{QueueID: item.QueueID, Position: item.Position, ExecutionID: item.ExecutionID, Status: item.Status, CreatedAt: item.CreatedAt})
	}
	return result, nil
}

// Interrupt accepts a cancellation request; it does not wait for task cleanup.
func (r *SessionRuntime) Interrupt(ctx context.Context, executionID string) (bool, error) {
	if r == nil || r.core == nil || ctx == nil || executionID == "" {
		return false, errors.New("session runtime, context, and execution id are required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return r.core.interruptExecution(ctx, r.sessionID, executionID)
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

func (r *SessionRuntime) DiscardPaused(ctx context.Context) (bool, error) {
	if r == nil || r.core == nil || ctx == nil {
		return false, errors.New("session runtime and context are required")
	}
	deleted, err := r.core.discardPaused(ctx, r.sessionID)
	if deleted {
		if saved, getErr := r.core.GetSession(ctx, r.sessionID); getErr == nil && r.core.verifySessionWorkspaceIdentity(saved) == nil {
			r.core.scheduleQueueDrain(r.sessionID)
		}
	}
	return deleted, err
}
