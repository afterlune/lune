package core

import (
	"context"
	"errors"

	coreruntime "github.com/afterlune/lune/app/internal/host/internal/runtime"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// SessionRuntime is a handle to one session's turns, event log, and pending
// requests. Accepted turns outlive the context used to submit them.
type SessionRuntime struct {
	impl *coreruntime.SessionRuntime
}

// SessionID returns the session identifier owned by this runtime handle.
func (r *SessionRuntime) SessionID() string {
	if r == nil || r.impl == nil {
		return ""
	}
	return r.impl.SessionID()
}

// Close releases this runtime's session ownership.
func (r *SessionRuntime) Close(ctx context.Context) error {
	if r == nil || r.impl == nil {
		return nil
	}
	return wrapError(r.impl.Close(ctx))
}

// Model returns the configured model identifier for this session.
func (r *SessionRuntime) Model(ctx context.Context) string {
	if r == nil || r.impl == nil {
		return ""
	}
	return r.impl.Model(ctx)
}

// State returns the current task and queue snapshot for this session.
func (r *SessionRuntime) State(ctx context.Context) (RuntimeState, error) {
	if r == nil || r.impl == nil {
		return RuntimeState{}, errors.New("session runtime is nil")
	}
	state, err := r.impl.State(ctx)
	return fromInternalRuntimeState(state), wrapError(err)
}

// SubmitTurn enqueues or starts a turn on this session.
func (r *SessionRuntime) SubmitTurn(ctx context.Context, request TurnRequest, mode SubmissionMode) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.SubmitTurn(ctx, toInternalTurnRequest(request), coreruntime.SubmissionMode(mode))
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// SubmitTurnWithID submits a turn with durable idempotency.
func (r *SessionRuntime) SubmitTurnWithID(ctx context.Context, request TurnRequest, mode SubmissionMode, submissionID string, digest []byte) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.SubmitTurnWithID(ctx, toInternalTurnRequest(request), coreruntime.SubmissionMode(mode), submissionID, digest)
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// SubmitAnalysisTurnWithID submits an analysis turn with source metadata.
func (r *SessionRuntime) SubmitAnalysisTurnWithID(ctx context.Context, request TurnRequest, mode SubmissionMode, submissionID string, digest []byte, analysis AnalysisMetadata) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.SubmitAnalysisTurnWithID(ctx, toInternalTurnRequest(request), coreruntime.SubmissionMode(mode), submissionID, digest, toInternalAnalysisMetadata(analysis))
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// ReplaceHistoryAndSubmitTurnWithID atomically rewinds userTurns and submits a replacement turn.
func (r *SessionRuntime) ReplaceHistoryAndSubmitTurnWithID(ctx context.Context, userTurns int, historyDigest string, request TurnRequest, submissionID string, digest []byte) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.ReplaceHistoryAndSubmitTurnWithID(ctx, userTurns, historyDigest, toInternalTurnRequest(request), submissionID, digest)
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// CancelPendingTurns interrupts the active turn and cancels queued turns.
func (r *SessionRuntime) CancelPendingTurns(ctx context.Context) ([]string, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	affected, err := r.impl.CancelPendingTurns(ctx)
	return affected, wrapError(err)
}

// CancelQueuedTurn removes one queued turn that has not started.
func (r *SessionRuntime) CancelQueuedTurn(ctx context.Context, executionID string) error {
	if r == nil || r.impl == nil {
		return errors.New("session runtime is nil")
	}
	return wrapError(r.impl.CancelQueuedTurn(ctx, executionID))
}

// ReplaceQueuedTurnInput replaces a queued turn's input and cancels later queued turns.
func (r *SessionRuntime) ReplaceQueuedTurnInput(ctx context.Context, executionID string, input TaskInput) (TurnSubmission, []string, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, nil, errors.New("session runtime is nil")
	}
	sub, cancelled, err := r.impl.ReplaceQueuedTurnInput(ctx, executionID, coreruntime.TaskInput{Raw: input.Raw})
	return fromInternalTurnSubmission(sub), cancelled, wrapError(err)
}

// WaitTurn returns the durable outcome for an accepted execution.
func (r *SessionRuntime) WaitTurn(ctx context.Context, executionID string) (TurnResult, error) {
	if r == nil || r.impl == nil {
		return TurnResult{}, errors.New("session runtime is nil")
	}
	res, err := r.impl.WaitTurn(ctx, executionID)
	return fromInternalTaskResult(res), wrapError(err)
}

// GetTurnResult reads a durable turn outcome without waiting.
func (r *SessionRuntime) GetTurnResult(ctx context.Context, executionID string) (TurnResult, bool, error) {
	if r == nil || r.impl == nil {
		return TurnResult{}, false, errors.New("session runtime is nil")
	}
	res, ok, err := r.impl.GetTurnResult(ctx, executionID)
	return fromInternalTaskResult(res), ok, wrapError(err)
}

// Interrupt requests cancellation of an active execution.
func (r *SessionRuntime) Interrupt(ctx context.Context, executionID string) (bool, error) {
	if r == nil || r.impl == nil {
		return false, errors.New("session runtime is nil")
	}
	ok, err := r.impl.Interrupt(ctx, executionID)
	return ok, wrapError(err)
}

// Recover resumes a paused task on this session.
func (r *SessionRuntime) Recover(ctx context.Context, options ...ExecutionOptions) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.Recover(ctx, toInternalExecutionOptionsSlice(options)...)
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// RecoverWithPermissionLimit resumes a paused task without exceeding limit.
func (r *SessionRuntime) RecoverWithPermissionLimit(ctx context.Context, limit PermissionMode, options ...ExecutionOptions) (TurnSubmission, error) {
	if r == nil || r.impl == nil {
		return TurnSubmission{}, errors.New("session runtime is nil")
	}
	sub, err := r.impl.RecoverWithPermissionLimit(ctx, coreruntime.PermissionMode(limit), toInternalExecutionOptionsSlice(options)...)
	return fromInternalTurnSubmission(sub), wrapError(err)
}

// DiscardPaused removes a paused task checkpoint on this session.
func (r *SessionRuntime) DiscardPaused(ctx context.Context) (bool, error) {
	if r == nil || r.impl == nil {
		return false, errors.New("session runtime is nil")
	}
	deleted, err := r.impl.DiscardPaused(ctx)
	return deleted, wrapError(err)
}

// PendingRequests returns durable items awaiting host resolution.
func (r *SessionRuntime) PendingRequests(ctx context.Context) ([]PendingRequest, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	list, err := r.impl.PendingRequests(ctx)
	if err != nil {
		return nil, wrapError(err)
	}
	if list == nil {
		return nil, nil
	}
	out := make([]PendingRequest, len(list))
	for i, p := range list {
		out[i] = fromInternalPendingRequest(p)
	}
	return out, nil
}

// PendingModelRecovery returns the pending model recovery record, if any.
func (r *SessionRuntime) PendingModelRecovery(ctx context.Context) (PendingModelRecovery, bool, error) {
	if r == nil || r.impl == nil {
		return PendingModelRecovery{}, false, errors.New("session runtime is nil")
	}
	m, ok, err := r.impl.PendingModelRecovery(ctx)
	if err != nil || !ok {
		return PendingModelRecovery{}, ok, wrapError(err)
	}
	return *fromInternalPendingModelRecovery(&m), true, nil
}

// ResolveApprovalDecision answers a pending tool approval request.
func (r *SessionRuntime) ResolveApprovalDecision(ctx context.Context, id string, decision publictool.ApprovalDecision) error {
	if r == nil || r.impl == nil {
		return errors.New("session runtime is nil")
	}
	return wrapError(r.impl.ResolveApprovalDecision(ctx, id, decision))
}

// ResolveToolRecovery resolves an unknown-outcome tool invocation.
func (r *SessionRuntime) ResolveToolRecovery(ctx context.Context, invocationID string, choice ToolRecoveryResolution) error {
	if r == nil || r.impl == nil {
		return errors.New("session runtime is nil")
	}
	return wrapError(r.impl.ResolveToolRecovery(ctx, invocationID, coreruntime.ToolRecoveryResolution{Decision: coreruntime.ToolRecoveryDecision(choice.Decision), Output: choice.Output}))
}

// PendingExternalWaits returns durable external wait suspensions for this session.
func (r *SessionRuntime) PendingExternalWaits(ctx context.Context) ([]ExternalWaitInfo, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	waits, err := r.impl.PendingExternalWaits(ctx)
	return fromInternalExternalWaitInfos(waits), wrapError(err)
}

// CompleteExternalWait resolves a suspended external wait.
func (r *SessionRuntime) CompleteExternalWait(ctx context.Context, waitID string, result ExternalWaitResult) error {
	if r == nil || r.impl == nil {
		return errors.New("session runtime is nil")
	}
	return wrapError(r.impl.CompleteExternalWait(ctx, waitID, toInternalExternalWaitResult(result)))
}

// CompleteExternalWaitWithPermissionLimit resolves a suspended external wait under limit.
func (r *SessionRuntime) CompleteExternalWaitWithPermissionLimit(ctx context.Context, waitID string, result ExternalWaitResult, permissionLimit PermissionMode) error {
	if r == nil || r.impl == nil {
		return errors.New("session runtime is nil")
	}
	return wrapError(r.impl.CompleteExternalWaitWithPermissionLimit(ctx, waitID, toInternalExternalWaitResult(result), coreruntime.PermissionMode(permissionLimit)))
}

// RecentRuntimeEvents returns the latest durable runtime events for this session.
func (r *SessionRuntime) RecentRuntimeEvents(ctx context.Context, limit int) ([]Event, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	events, err := r.impl.RecentRuntimeEvents(ctx, limit)
	if err != nil {
		return nil, wrapError(err)
	}
	if events == nil {
		return nil, nil
	}
	out := make([]Event, len(events))
	for i, e := range events {
		out[i] = fromInternalEvent(e)
	}
	return out, nil
}

// SubscribeEvents replays durable events after afterCursor and streams live events.
func (r *SessionRuntime) SubscribeEvents(ctx context.Context, afterCursor int64) (<-chan Event, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	src, err := r.impl.SubscribeEvents(ctx, afterCursor)
	if err != nil {
		return nil, wrapError(err)
	}
	return adaptEventChannel(src), nil
}

// SubscribeEventsWithReplayComplete replays durable events, emits
// EventRuntimeReplayComplete, and then streams live events.
func (r *SessionRuntime) SubscribeEventsWithReplayComplete(ctx context.Context, afterCursor int64) (<-chan Event, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	src, err := r.impl.SubscribeEventsWithReplayComplete(ctx, afterCursor)
	if err != nil {
		return nil, wrapError(err)
	}
	return adaptEventChannel(src), nil
}

func adaptEventChannel(src <-chan coreruntime.Event) <-chan Event {
	out := make(chan Event, 64)
	go func() {
		defer close(out)
		for event := range src {
			out <- fromInternalEvent(event)
		}
	}()
	return out
}

// HostToolContext scopes a host-initiated operation to this session.
func (r *SessionRuntime) HostToolContext(ctx context.Context) (context.Context, error) {
	if r == nil || r.impl == nil {
		return nil, errors.New("session runtime is nil")
	}
	out, err := r.impl.HostToolContext(ctx)
	return out, wrapError(err)
}
