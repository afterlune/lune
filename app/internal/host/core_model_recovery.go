package core

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

var ErrModelRetryNotReady = errors.New("model retry is not ready; wait until RetryNotBefore")

type ModelFailure = publicmodel.Failure

// PendingModelRecovery identifies a saved request and its current recovery policy.
type PendingModelRecovery struct {
	RunID        string       `json:"runId"`
	InvocationID string       `json:"invocationId"`
	CallID       string       `json:"callId"`
	ExecutionID  string       `json:"executionId"`
	Failure      ModelFailure `json:"failure"`
}

func (r *SessionRuntime) PendingModelRecovery(ctx context.Context) (PendingModelRecovery, bool, error) {
	if r == nil || r.core == nil || ctx == nil {
		return PendingModelRecovery{}, false, errors.New("session runtime and context are required")
	}
	return r.core.pendingModelRecovery(ctx, r.sessionID)
}

func (c *Core) pendingModelRecovery(ctx context.Context, sessionID string) (PendingModelRecovery, bool, error) {
	cp, err := c.checkpoints.summaryFor(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return PendingModelRecovery{}, false, nil
	}
	if err != nil {
		return PendingModelRecovery{}, false, err
	}
	recovery, ok := checkpointModelRecovery(cp)
	if ok && recovery.Failure.Automatic {
		q, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, recovery.ExecutionID)
		if err != nil {
			return PendingModelRecovery{}, false, err
		}
		recovery.Failure.Automatic = found && retryPending(q)
	}
	return recovery, ok, nil
}
func checkpointModelRecovery(cp checkpointSummary) (PendingModelRecovery, bool) {
	if cp.Wait == agentloop.ModelRecoveryContinuation && cp.State.ModelFailure != nil {
		return PendingModelRecovery{RunID: cp.State.RunID, InvocationID: cp.WaitOwner, CallID: cp.WaitID(), ExecutionID: cp.State.ExecutionID, Failure: *cp.State.ModelFailure}, true
	}
	return PendingModelRecovery{}, false
}

func (c *Core) onModelRecoveryEvent(ctx context.Context, task TaskState, state agentloop.State, stage string, failure publicmodel.Failure) {
	kind := EventModelRetry
	if stage == "required" {
		if failure.Automatic {
			return
		}
		kind = EventModelRecoveryRequired
	}
	if stage == "resumed" {
		kind = EventModelRecoveryResumed
	}
	c.emitWithContext(ctx, Event{Kind: kind, SessionID: task.SessionID, TaskID: task.TaskID, ExecutionID: state.ExecutionID, AgentID: state.AgentID, Provider: state.Provider, ModelProfile: state.ModelProfile, Model: state.Model, ModelFailure: &failure})
}
