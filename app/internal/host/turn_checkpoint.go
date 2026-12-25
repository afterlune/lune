package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type checkpointReader struct {
	agentloop.Checkpoints
	results storage.TurnResultReader
}

func (r checkpointReader) PendingHistoryFor(ctx context.Context, sessionID string) (*model.ResponseInput, error) {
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

func (r checkpointReader) PendingStateFor(ctx context.Context, sessionID string) (agentloop.State, bool, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if err != nil || cp.Completed {
		return agentloop.State{}, false, err
	}
	return cp.State, true, nil
}

// PendingToolApprovals returns all durable tool-approval waits recorded on
// the session's active checkpoint.
func (r checkpointReader) PendingToolApprovals(ctx context.Context, sessionID string) ([]storedApproval, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return checkpointApprovals(cp), nil
}
func checkpointApprovals(cp agentloop.Checkpoint) []storedApproval {
	state := &cp.State
	if cp.Wait != agentloop.ToolApprovalContinuation || state.PendingApproval == nil {
		return nil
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
	return []storedApproval{{
		Revision:                    cp.Revision,
		extensions:                  state.Extensions,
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
	}}
}

// PendingExternalWaits returns all durable external wait suspensions recorded on
// the session's active checkpoint.
func (r checkpointReader) PendingExternalWaits(ctx context.Context, sessionID string) ([]storedExternalWait, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return checkpointWaits(cp), nil
}
func checkpointWaits(cp agentloop.Checkpoint) []storedExternalWait {
	state := &cp.State
	if cp.Wait != agentloop.ExternalWaitContinuation || state.PendingExternalWait == nil {
		return nil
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
	return []storedExternalWait{{
		extensions:   state.Extensions,
		Revision:     cp.Revision,
		ID:           id,
		RunID:        state.RunID,
		InvocationID: cp.WaitOwner,
		CallID:       cp.WaitID(),
		ExecutionID:  state.ExecutionID,
		Wait:         w,
	}}
}

func (r checkpointReader) CheckpointForSession(ctx context.Context, sessionID string) (agentloop.Checkpoint, error) {
	cp, err := r.Load(ctx, r.CheckpointID(sessionID))
	if err != nil {
		return cp, err
	}
	receipt, found, err := r.results.TurnResult(ctx, sessionID, cp.State.ExecutionID)
	if err != nil {
		return agentloop.Checkpoint{}, err
	}
	if found && storage.IsTerminal(receipt.Status) {
		return agentloop.Checkpoint{}, storage.ErrCheckpointNotFound
	}
	return cp, nil
}

// Only the queue owner reclaims committed work. The observed revision is
// carried through cleanup so a newer checkpoint can never be deleted.
func (c *Core) cleanupTerminalRun(ctx context.Context, sessionID, expected string) error {
	r := c.checkpoints
	var cp storage.CheckpointRef
	var err error
	if db, ok := r.Store.(storage.ConversationStore); ok {
		cp, err = db.CheckpointIdentity(ctx, r.CheckpointID(sessionID))
	} else {
		var row storage.Checkpoint
		row, err = r.Store.LoadCheckpoint(ctx, r.CheckpointID(sessionID))
		cp = storage.CheckpointRef{SessionID: sessionID, RunID: row.RunID, ExecutionID: row.ExecutionID, Revision: row.Revision}
	}
	if errors.Is(err, storage.ErrNotFound) {
		return c.cleanupTerminalChildren(ctx, sessionID)
	}
	if err != nil {
		return err
	}
	if expected != "" && cp.ExecutionID != expected {
		return storage.ErrCheckpointConflict
	}
	result, found, err := r.results.TurnResult(ctx, sessionID, cp.ExecutionID)
	if err != nil {
		return err
	}
	if !found || !storage.IsTerminal(result.Status) {
		if expected != "" {
			return storage.ErrCheckpointConflict
		}
		return nil
	}
	if err := c.cleanupTerminalChildren(ctx, sessionID); err != nil {
		return err
	}
	if err := r.Store.DeleteCheckpoint(ctx, cp.RunID, cp.ExecutionID, cp.Revision); err != nil {
		if errors.Is(err, storage.ErrCheckpointConflict) {
			if _, loadErr := r.Store.LoadCheckpoint(ctx, cp.RunID); errors.Is(loadErr, storage.ErrNotFound) {
				return nil
			}
		}
		return fmt.Errorf("remove committed checkpoint: %w", err)
	}
	return nil
}

func (r *turnContext) runID() string {
	return r.CheckpointID(r.sessionID)
}

func (r *turnContext) RunID() string {
	return r.runID()
}

func (r checkpointReader) CheckpointID(sessionID string) string {
	return storage.SessionRunID(sessionID)
}
