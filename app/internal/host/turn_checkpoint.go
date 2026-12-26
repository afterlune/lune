package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune"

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

// Metadata reads use the same checkpoint identity validation as execution.
// Shadow the conversation fields so inline stores also skip decoding items.
type skippedConversation struct{}

func (*skippedConversation) UnmarshalJSON([]byte) error { return nil }

type checkpointState struct {
	agentloop.State
	History    skippedConversation `json:"history"`
	Transcript skippedConversation `json:"transcript"`
	Origins    skippedConversation `json:"origins"`
}
type checkpointSummary = lune.Checkpoint[checkpointState]

func (r checkpointReader) loadSummary(ctx context.Context, run string) (checkpointSummary, error) {
	var raw storage.Checkpoint
	var err error
	if db, ok := r.Store.(storage.ConversationStore); ok {
		var h storage.CheckpointHeader
		h, err = db.LoadCheckpointHeader(ctx, run)
		raw = storage.Checkpoint(h)
	} else {
		raw, err = r.Store.LoadCheckpoint(ctx, run)
	}
	if err != nil {
		return checkpointSummary{}, err
	}
	return lune.DecodeCheckpoint[checkpointState](run, raw)
}

func (r checkpointReader) summaryFor(ctx context.Context, sessionID string) (checkpointSummary, error) {
	cp, err := r.loadSummary(ctx, r.CheckpointID(sessionID))
	if err != nil {
		return checkpointSummary{}, err
	}
	if err = r.checkReceipt(ctx, sessionID, cp.State.ExecutionID); err != nil {
		return checkpointSummary{}, err
	}
	return cp, nil
}

func (r checkpointReader) pendingSummary(ctx context.Context, sessionID string) (checkpointSummary, bool, error) {
	cp, err := r.summaryFor(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) || err == nil && cp.Completed {
		return checkpointSummary{}, false, nil
	}
	return cp, err == nil, err
}

// PendingToolApprovals returns all durable tool-approval waits recorded on
// the session's active checkpoint.
func (r checkpointReader) PendingToolApprovals(ctx context.Context, sessionID string) ([]storedApproval, error) {
	cp, err := r.summaryFor(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return checkpointApprovals(cp), nil
}
func checkpointApprovals(cp checkpointSummary) []storedApproval {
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
	cp, err := r.summaryFor(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return checkpointWaits(cp), nil
}
func checkpointWaits(cp checkpointSummary) []storedExternalWait {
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
	// A tool can reuse a correlation ID. A reply must address this exact
	// checkpoint, including when its receipt was inherited by a fork.
	id := fmt.Sprintf("%s:%d", state.ExecutionID, cp.Steps)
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
	if err = r.checkReceipt(ctx, sessionID, cp.State.ExecutionID); err != nil {
		return agentloop.Checkpoint{}, err
	}
	return cp, nil
}

func (r checkpointReader) checkReceipt(ctx context.Context, sessionID, executionID string) error {
	receipt, found, err := r.results.TurnResult(ctx, sessionID, executionID)
	if err != nil {
		return err
	}
	if found && storage.IsTerminal(receipt.Status) {
		return storage.ErrCheckpointNotFound
	}
	return nil
}

func (r checkpointReader) checkpointIdentity(ctx context.Context, id string) (storage.CheckpointRef, error) {
	run := r.CheckpointID(id)
	if db, ok := r.Store.(storage.ConversationStore); ok {
		return db.CheckpointIdentity(ctx, run)
	}
	row, err := r.Store.LoadCheckpoint(ctx, run)
	return storage.CheckpointRef{SessionID: id, RunID: run, ExecutionID: row.ExecutionID, Revision: row.Revision}, err
}

func (c *Core) finishExecutionResources(ctx context.Context, sessionID, executionID string) error {
	for _, r := range c.resources {
		if err := r.FinishExecution(ctx, sessionID, executionID); err != nil {
			return err
		}
	}
	return nil
}

// Only the queue owner reclaims committed work. The observed revision is
// carried through cleanup so a newer checkpoint can never be deleted.
func (c *Core) cleanupTerminalRun(ctx context.Context, sessionID, expected string) error {
	r := c.checkpoints
	cp, err := r.checkpointIdentity(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		if expected != "" {
			if err := c.finishExecutionResources(ctx, sessionID, expected); err != nil {
				return err
			}
		}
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
	if err := c.finishExecutionResources(ctx, sessionID, cp.ExecutionID); err != nil {
		return err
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
