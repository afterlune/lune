package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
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

func (r *Responder) PendingStateFor(ctx context.Context, sessionID string) (agentgraph.State, bool, error) {
	return r.PendingStateForRunID(ctx, r.CheckpointID(sessionID))
}

func (r *Responder) PendingStateForRunID(ctx context.Context, runID string) (agentgraph.State, bool, error) {
	return pendingStateForRunID(ctx, r.store, runID)
}

func (r *Responder) loadPendingWaits(ctx context.Context, sessionID string) (graph.Checkpoint[agentgraph.State], []graph.PendingInvocation, error) {
	if ctx == nil {
		return graph.Checkpoint[agentgraph.State]{}, nil, errors.New("context is nil")
	}
	var cp graph.Checkpoint[agentgraph.State]
	var pending []graph.PendingInvocation
	if r.execution != nil && r.runID() == r.CheckpointID(sessionID) {
		pending = r.execution.Pending()
		var err error
		cp, err = r.execution.Checkpoint()
		if err != nil {
			return graph.Checkpoint[agentgraph.State]{}, nil, err
		}
		return cp, pending, nil
	}
	var err error
	cp, err = r.store.Load(ctx, r.CheckpointID(sessionID))
	if err != nil {
		if errors.Is(err, checkpoint.ErrNotFound) {
			return graph.Checkpoint[agentgraph.State]{}, nil, nil
		}
		return graph.Checkpoint[agentgraph.State]{}, nil, err
	}
	for _, invocation := range cp.Invocations {
		if invocation.Status == graph.InvocationWaiting {
			pending = append(pending, graph.PendingInvocation{
				InvocationID: invocation.ID, CallID: invocation.CallID, Node: invocation.Node, Continuation: invocation.Continuation,
			})
		}
	}
	return cp, pending, nil
}

func findWaitInvocationState(cp graph.Checkpoint[agentgraph.State], wait graph.PendingInvocation) *agentgraph.State {
	for index := range cp.Invocations {
		invocation := &cp.Invocations[index]
		if invocation.ID == wait.InvocationID && invocation.CallID == wait.CallID {
			return &invocation.State
		}
	}
	return nil
}

func (r *Responder) PendingUserQuestion(ctx context.Context, sessionID string) (PendingQuestion, bool, error) {
	cp, pending, err := r.loadPendingWaits(ctx, sessionID)
	if err != nil {
		return PendingQuestion{}, false, err
	}
	for _, wait := range pending {
		if wait.Continuation != agentgraph.UserQuestionContinuation {
			continue
		}
		state := findWaitInvocationState(cp, wait)
		if state == nil {
			continue
		}
		if len(state.UserQuestions) == 0 {
			return PendingQuestion{}, false, errors.New("legacy single-question checkpoint cannot be resumed; discard and restart this turn")
		}
		return PendingQuestion{
			ID: wait.CallID, AgentID: state.AgentID, RunID: cp.RunID,
			InvocationID: wait.InvocationID, CallID: wait.CallID, ExecutionID: state.ExecutionID,
			Questions: state.UserQuestions,
		}, true, nil
	}
	return PendingQuestion{}, false, nil
}

// PendingToolApprovals returns all durable tool-approval waits recorded on
// the session's active checkpoint.
func (r *Responder) PendingToolApprovals(ctx context.Context, sessionID string) ([]PendingApproval, error) {
	cp, pending, err := r.loadPendingWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var approvals []PendingApproval
	for _, wait := range pending {
		if wait.Continuation != agentgraph.ToolApprovalContinuation {
			continue
		}
		state := findWaitInvocationState(cp, wait)
		if state == nil || state.PendingApproval == nil {
			continue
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
		approvals = append(approvals, PendingApproval{
			PermissionMode:              state.PermissionOverride,
			ID:                          wait.CallID,
			AgentID:                     agentID,
			RunID:                       cp.RunID,
			InvocationID:                wait.InvocationID,
			CallID:                      wait.CallID,
			ExecutionID:                 state.ExecutionID,
			Tool:                        pa.Tool,
			Arguments:                   append(json.RawMessage(nil), pa.Arguments...),
			PathGrant:                   grant,
			AutoReviewReason:            pa.AutoReviewReason,
			Fingerprint:                 pa.Fingerprint,
			RequireExplicitConfirmation: pa.RequireExplicitConfirmation,
		})
	}
	return approvals, nil
}

// PendingSubagentDispatches returns all durable async subagent dispatch waits
// recorded on the session's active checkpoint.
func (r *Responder) PendingSubagentDispatches(ctx context.Context, sessionID string) ([]PendingSubagentDispatch, error) {
	cp, pending, err := r.loadPendingWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var dispatches []PendingSubagentDispatch
	for _, wait := range pending {
		if wait.Continuation != agentgraph.SubagentDispatchContinuation {
			continue
		}
		state := findWaitInvocationState(cp, wait)
		if state == nil || state.PendingSubagentDispatch == nil {
			continue
		}
		d := *state.PendingSubagentDispatch
		d.Assignments = append([]agentgraph.TeamAssignment(nil), d.Assignments...)
		d.BranchModes = append([]string(nil), d.BranchModes...)
		id := d.DispatchID
		if id == "" {
			id = wait.CallID
		}
		dispatches = append(dispatches, PendingSubagentDispatch{
			ID:           id,
			RunID:        cp.RunID,
			InvocationID: wait.InvocationID,
			CallID:       wait.CallID,
			ExecutionID:  state.ExecutionID,
			Dispatch:     d,
		})
	}
	return dispatches, nil
}

// PendingExternalWaits returns all durable external wait suspensions recorded on
// the session's active checkpoint.
func (r *Responder) PendingExternalWaits(ctx context.Context, sessionID string) ([]PendingExternalWait, error) {
	cp, pending, err := r.loadPendingWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var waits []PendingExternalWait
	for _, wait := range pending {
		if wait.Continuation != agentgraph.ExternalWaitContinuation {
			continue
		}
		state := findWaitInvocationState(cp, wait)
		if state == nil || state.PendingExternalWait == nil {
			continue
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
			id = wait.CallID
		}
		waits = append(waits, PendingExternalWait{
			ID:           id,
			RunID:        cp.RunID,
			InvocationID: wait.InvocationID,
			CallID:       wait.CallID,
			ExecutionID:  state.ExecutionID,
			Wait:         w,
		})
	}
	return waits, nil
}

// CheckpointForSession uses luneGraph's durable completion contract: Store.Load
// returns Completed, Final, Failure, and HadLocalFailures, and Store.Delete
// removes the checkpoint after the session transaction commits.
func (r *Responder) CheckpointForSession(ctx context.Context, sessionID string) (graph.Checkpoint[agentgraph.State], error) {
	return r.store.Load(ctx, r.CheckpointID(sessionID))
}

func (r *Responder) DeleteCompletedRunForSession(ctx context.Context, sessionID string) error {
	err := r.store.Delete(context.WithoutCancel(ctx), r.CheckpointID(sessionID))
	if errors.Is(err, checkpoint.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete completed task checkpoint: %w", err)
	}
	return nil
}

func pendingStateForRunID(ctx context.Context, store graph.Store[agentgraph.State], runID string) (agentgraph.State, bool, error) {
	checkpoint, err := store.Load(ctx, runID)
	if err != nil {
		return agentgraph.State{}, false, err
	}
	if checkpoint.Completed {
		return agentgraph.State{}, false, nil
	}
	for _, invocation := range checkpoint.Invocations {
		if invocation.ID == "i1" && invocation.Status != graph.InvocationEnded && invocation.Status != graph.InvocationFailed && invocation.Status != graph.InvocationJoined {
			return invocation.State, true, nil
		}
	}
	for index := len(checkpoint.Invocations) - 1; index >= 0; index-- {
		invocation := checkpoint.Invocations[index]
		if invocation.Status == graph.InvocationEnded || invocation.Status == graph.InvocationFailed || invocation.Status == graph.InvocationJoined {
			continue
		}
		return invocation.State, true, nil
	}
	if checkpoint.Final != nil {
		return *checkpoint.Final, true, nil
	}
	return agentgraph.State{}, false, nil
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
