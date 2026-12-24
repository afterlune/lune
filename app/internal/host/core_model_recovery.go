package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

var ErrModelRetryNotReady = errors.New("model retry is not ready; wait until RetryNotBefore")

type ModelFailure = publicmodel.Failure

// PendingModelRecovery identifies the saved request awaiting explicit recovery.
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
	cp, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return PendingModelRecovery{}, false, nil
	}
	if err != nil {
		return PendingModelRecovery{}, false, err
	}
	if cp.Wait == agentloop.ModelRecoveryContinuation && cp.State.ModelFailure != nil {
		return PendingModelRecovery{RunID: cp.State.RunID, InvocationID: cp.WaitOwner, CallID: cp.WaitID(), ExecutionID: cp.State.ExecutionID, Failure: *cp.State.ModelFailure}, true, nil
	}
	return PendingModelRecovery{}, false, nil
}

func (c *Core) admitModelRecovery(ctx context.Context, sessionID string) error {
	cp, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if cp.Wait != agentloop.ModelRecoveryContinuation || cp.State.ModelFailure == nil {
		return nil
	}
	expected := storage.CheckpointRef{SessionID: sessionID, RunID: cp.State.RunID, ExecutionID: cp.State.ExecutionID, Revision: cp.Revision}
	_, err = c.replies.PutResumeInput(ctx, expected, storage.ResumeInput{RunID: expected.RunID, InvocationID: cp.WaitOwner, CallID: cp.WaitID(), Payload: json.RawMessage(`""`)})
	return err
}

func (c *Core) modelFailureArtifact(ctx context.Context, sessionID string) (json.RawMessage, error) {
	state, found, err := c.checkpoints.PendingStateFor(ctx, sessionID)
	if err != nil || !found || state.ModelFailure == nil {
		return nil, err
	}
	return json.Marshal(state.ModelFailure)
}

func (c *Core) onModelRecoveryEvent(ctx context.Context, sessionID string, state agentloop.State, stage string, failure publicmodel.Failure) {
	kind := EventModelRetry
	if stage == "required" {
		kind = EventModelRecoveryRequired
	}
	if stage == "resumed" {
		kind = EventModelRecoveryResumed
	}
	task, _ := c.StateForSession(sessionID)
	c.emitWithContext(ctx, Event{Kind: kind, SessionID: sessionID, TaskID: task.TaskID, ExecutionID: state.ExecutionID, AgentID: state.AgentID, Provider: state.Provider, ModelProfile: state.ModelProfile, Model: state.Model, ModelFailure: &failure})
}
