package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// CompletionInput is the frozen attempt state, also available on crash takeover.
// Hooks must not perform side effects. Conflicting document updates can cause
// preparation to run again.
type CompletionInput struct {
	SessionID, ExecutionID string
	Status                 TaskStatus
	PermissionMode         PermissionMode
	NoInteractiveDecisions bool
	Extensions             map[string]json.RawMessage
}

// CompletionChange joins a version-checked document mutation to the turn's
// receipt. A follow-up runs only if no other work was already accepted.
// Rejected replaces Document if the host cannot admit the requested follow-up.
type CompletionChange struct {
	Document storage.DocumentMutation
	FollowUp *TurnRequest
	Rejected *storage.DocumentMutation
}

type CompletionHook func(context.Context, CompletionInput) (*CompletionChange, error)

type prepareContinuation func(context.Context, string, TurnRequest, runOutcome) (*storage.FollowUp, error)

func (q *sessionQueue) complete(ctx context.Context, turn storage.TurnCompletion, outcome runOutcome, prepare prepareContinuation) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		prepared := turn
		for _, hook := range q.completionHooks {
			if hook == nil {
				continue
			}
			change, err := hook(ctx, CompletionInput{
				SessionID: turn.SessionID, ExecutionID: turn.ExecutionID, Status: outcome.Status,
				PermissionMode: PermissionMode(outcome.permissionMode), NoInteractiveDecisions: outcome.noInteractive,
				Extensions: cloneRawJSONMap(outcome.extensions),
			})
			if err != nil {
				return err
			}
			if change == nil {
				continue
			}
			if prepared.Document != nil {
				return errors.New("multiple extensions requested the same turn completion")
			}
			prepared.Document = &change.Document
			if change.FollowUp == nil {
				continue
			}
			if outcome.Status != TaskCompleted {
				return errors.New("automatic continuation requires a completed turn")
			}
			next, err := prepare(ctx, turn.SessionID, *change.FollowUp, outcome)
			if err != nil {
				if change.Rejected == nil || ctx.Err() != nil {
					return err
				}
				prepared.Document = change.Rejected
				continue
			}
			prepared.FollowUp = next
		}
		_, err := q.store.CompleteQueuedTurn(ctx, prepared)
		if prepared.Document == nil || !errors.Is(err, storage.ErrDocumentConflict) {
			return err
		}
	}
}

func (c *Core) prepareFollowUp(ctx context.Context, sessionID string, request TurnRequest, source runOutcome) (*storage.FollowUp, error) {
	if request.Document != nil || request.SubmissionID != "" || len(request.SubmissionDigest) > 0 {
		return nil, errors.New("automatic continuation must use the parent completion transaction")
	}
	if source.permissionMode == "" {
		return nil, errors.New("automatic continuation requires an effective permission mode")
	}
	ceiling := PermissionMode(source.permissionMode)
	if request.PermissionLimit != "" {
		var err error
		ceiling, err = c.capPermissionMode(ceiling, request.PermissionLimit)
		if err != nil {
			return nil, err
		}
	}
	request.PermissionLimit = ceiling
	request.NoInteractiveDecisions = request.NoInteractiveDecisions || source.noInteractive
	stored, saved, err := c.prepareTurnRequest(ctx, sessionID, request)
	if err != nil {
		return nil, err
	}
	if saved.Delegation != nil {
		return nil, errManagedChild
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encode continuation: %w", err)
	}
	executionID, err := newID()
	if err != nil {
		return nil, err
	}
	queueID, err := newID()
	if err != nil {
		return nil, err
	}
	turn := storage.QueuedTurn{SessionID: sessionID, QueueID: queueID, ExecutionID: executionID, Request: data, Status: storage.QueuedTurnQueued}
	return &storage.FollowUp{Turn: turn, Event: queuedEvent(turn, "")}, nil
}
