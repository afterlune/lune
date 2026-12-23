package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (r *Responder) PendingHistoryFor(ctx context.Context, sessionID string) (*model.ResponseInput, error) {
	state, ok, err := r.PendingStateFor(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	if state.Transcript.Items != nil || state.Transcript.Text != nil {
		return model.NewResponseInputItems(responseHistoryItems(&state.Transcript)...), nil
	}
	return model.NewResponseInputItems(responseHistoryItems(&state.History)...), nil
}

func (r *Responder) PendingStateFor(ctx context.Context, sessionID string) (agentloop.State, bool, error) {
	return r.PendingStateForRunID(ctx, r.CheckpointID(sessionID))
}

func (r *Responder) PendingStateForRunID(ctx context.Context, runID string) (agentloop.State, bool, error) {
	return pendingStateForRunID(ctx, r.store, runID)
}

// PendingToolApprovals returns all durable tool-approval waits recorded on
// the session's active checkpoint.
func (r *Responder) PendingToolApprovals(ctx context.Context, sessionID string) ([]PendingApproval, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state := &cp.State
	if cp.Wait != agentloop.ToolApprovalContinuation || state.PendingApproval == nil {
		return nil, nil
	}
	pa := state.PendingApproval
	var grant *publictool.PathGrant
	if pa.PathGrant != nil {
		g := *pa.PathGrant
		grant = &g
	}
	agentID := pa.AgentID
	if agentID == "" {
		agentID = state.AgentID
	}
	return []PendingApproval{{
		PermissionMode:              state.PermissionOverride,
		ID:                          cp.WaitID(),
		AgentID:                     agentID,
		RunID:                       state.RunID,
		InvocationID:                cp.WaitOwner,
		CallID:                      cp.WaitID(),
		ExecutionID:                 state.ExecutionID,
		Tool:                        pa.Tool,
		Arguments:                   append(json.RawMessage(nil), pa.Arguments...),
		PathGrant:                   grant,
		Reason:                      pa.Reason,
		Fingerprint:                 pa.Fingerprint,
		RequireExplicitConfirmation: pa.RequireExplicitConfirmation,
	}}, nil
}

// PendingExternalWaits returns all durable external wait suspensions recorded on
// the session's active checkpoint.
func (r *Responder) PendingExternalWaits(ctx context.Context, sessionID string) ([]PendingExternalWait, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state := &cp.State
	if cp.Wait != agentloop.ExternalWaitContinuation || state.PendingExternalWait == nil {
		return nil, nil
	}
	w := *state.PendingExternalWait
	if state.PendingExternalWait.ResumeAt != nil {
		ts := state.PendingExternalWait.ResumeAt.UTC()
		w.ResumeAt = &ts
	}
	if len(state.PendingExternalWait.Metadata) > 0 {
		w.Metadata = append(json.RawMessage(nil), state.PendingExternalWait.Metadata...)
	}
	id := w.WaitID
	if id == "" {
		id = cp.WaitID()
	}
	return []PendingExternalWait{{
		ID:           id,
		RunID:        state.RunID,
		InvocationID: cp.WaitOwner,
		CallID:       cp.WaitID(),
		ExecutionID:  state.ExecutionID,
		Wait:         w,
	}}, nil
}

func (r *Responder) CheckpointForSession(ctx context.Context, sessionID string) (agentloop.Checkpoint, error) {
	return r.store.Load(ctx, r.CheckpointID(sessionID))
}

func (r *Responder) DeleteCompletedRunForSession(ctx context.Context, sessionID string) error {
	err := r.store.Delete(context.WithoutCancel(ctx), r.CheckpointID(sessionID))
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete completed task checkpoint: %w", err)
	}
	return nil
}

func pendingStateForRunID(ctx context.Context, store agentloop.Checkpoints, runID string) (agentloop.State, bool, error) {
	cp, err := store.Load(ctx, runID)
	if err != nil || cp.Completed {
		return agentloop.State{}, false, err
	}
	return cp.State, true, nil
}

func (r *Responder) runID() string {
	return r.CheckpointID(r.sessionID)
}

func (r *Responder) RunID() string {
	return r.runID()
}

func (r *Responder) CheckpointID(sessionID string) string {
	if sessionID == "" || sessionID == activeRunID {
		return activeRunID
	}
	return "lune-session-" + sessionID
}
