package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) ForkSession(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	var forked Session
	err := c.withSessionLock(sessionID, func() error {
		var err error
		forked, err = c.forkSessionOwned(ctx, sessionID)
		return err
	})
	return forked, err
}

func (c *Core) forkSessionOwned(ctx context.Context, sessionID string) (Session, error) {
	leave, err := c.queue.inboxes.enter(ctx, sessionID)
	if err != nil {
		return Session{}, err
	}
	defer leave()
	closed, running, _ := c.sessionActivity(sessionID)
	if closed {
		return Session{}, errors.New("core is closed")
	}
	if running {
		return Session{}, errors.New("cannot fork a session while its task is running")
	}
	db, paged := c.sessions.(storage.ConversationStore)
	load := c.getSession
	if paged {
		load = c.sessionHeader
	}
	saved, err := load(ctx, sessionID)
	if err == nil {
		err = c.checkForkChildren(ctx, saved)
	}
	if err != nil {
		return Session{}, err
	}
	forked, err := c.prepareSession(saved.History, saved.Settings, nil)
	if err != nil {
		return Session{}, err
	}
	forked.Origins = saved.Origins
	if paged && string(saved.History) == "[]" {
		target, err := sessionSnapshot(forked)
		if err != nil {
			return Session{}, err
		}
		forked.History, forked.Origins, err = db.ForkTranscript(ctx, sessionID, saved.UpdatedAt, target)
		if err != nil {
			return Session{}, err
		}
	} else if _, err := c.persistNewSession(ctx, forked); err != nil {
		return Session{}, err
	}
	lease, err := c.acquireSessionLock(ctx, forked.ID)
	if err != nil {
		_, cleanupErr := c.sessions.Delete(context.WithoutCancel(ctx), c.workspace, storage.SessionDeletion{ID: forked.ID})
		return Session{}, errors.Join(err, cleanupErr)
	}
	defer lease.Close()
	return forked, nil
}

// ForkPausedTask clones a paused, nonterminal task checkpoint into a sibling
// session. The fork stays paused unless it inherits an external answer,
// in which case it is queued and runs when the runtime opens.
func (c *Core) ForkPausedTask(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	var forked Session
	err := c.withSessionLock(sessionID, func() error {
		var err error
		forked, err = c.forkPausedTaskOwned(ctx, sessionID)
		return err
	})
	return forked, err
}

func (c *Core) forkPausedTaskOwned(ctx context.Context, sessionID string) (Session, error) {
	c.settings.lifecycle.RLock()
	defer c.settings.lifecycle.RUnlock()
	leave, err := c.queue.inboxes.enter(ctx, sessionID)
	if err != nil {
		return Session{}, err
	}
	defer leave()
	closed, running, draining := c.sessionActivity(sessionID)
	if closed {
		return Session{}, errors.New("core is closed")
	}
	if running || draining {
		return Session{}, errors.New("cannot fork a task while its session is running")
	}

	saved, err := c.getSession(ctx, sessionID)
	if err == nil {
		err = c.checkForkChildren(ctx, saved)
	}
	if err != nil {
		return Session{}, err
	}
	sourceRunID := c.checkpoints.CheckpointID(sessionID)
	sourceCheckpoint, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
	if err != nil {
		return Session{}, fmt.Errorf("load paused task checkpoint: %w", err)
	}
	if sourceCheckpoint.Completed {
		return Session{}, errors.New("cannot fork a completed task")
	}
	pending := sourceCheckpoint.State
	if err := c.currentConfig().validateResume(pending); err != nil {
		return Session{}, err
	}
	queuedTurns, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return Session{}, err
	}
	var sourceTurn *storage.QueuedTurn
	for i := range queuedTurns {
		if queuedTurns[i].ExecutionID == pending.ExecutionID && queuedTurns[i].Status == storage.QueuedTurnPaused {
			sourceTurn = &queuedTurns[i]
			break
		}
	}
	if sourceTurn == nil {
		return Session{}, errors.New("paused task is missing its durable turn record")
	}
	turnRequest, err := decodeStoredTurnRequest(sourceTurn.Request)
	if err != nil {
		return Session{}, fmt.Errorf("decode paused task request: %w", err)
	}
	for _, scope := range c.extensions.turnScopes {
		for _, state := range []map[string]json.RawMessage{turnRequest.Extensions, pending.Extensions} {
			if raw, ok := state[scope.Key]; ok {
				if err := scope.CheckFork(raw); err != nil {
					return Session{}, err
				}
				delete(state, scope.Key)
			}
		}
	}
	turnRequest.RetryAt = time.Time{}
	turnRequest.NetworkBinding = ""
	turnRequest.prepareResume(pending.Execution)
	pending.Execution = agentloop.ExecutionOptions(turnRequest.Execution)
	requestJSON, err := json.Marshal(turnRequest)
	if err != nil {
		return Session{}, fmt.Errorf("encode forked task request: %w", err)
	}
	newExecutionID, err := newID()
	if err != nil {
		return Session{}, err
	}
	newQueueID, err := newID()
	if err != nil {
		return Session{}, err
	}
	forkedSession, err := c.prepareSession(saved.History, saved.Settings, nil)
	if err != nil {
		return Session{}, err
	}
	forkedSession.Origins = saved.Origins
	forkLease, err := c.acquireSessionLock(ctx, forkedSession.ID)
	if err != nil {
		return Session{}, err
	}
	defer forkLease.Close()
	newRunID := c.checkpoints.CheckpointID(forkedSession.ID)
	forkedCheckpoint := sourceCheckpoint
	forkedCheckpoint.State = agentloop.RekeyForkState(pending, newRunID, newExecutionID)
	// An approval may already have moved from the inbox into the checkpoint.
	// Neither form authorizes a different session.
	var externalWaitID, externalWaitOwner string
	var answeredEvent json.RawMessage
	if sourceCheckpoint.Wait == agentloop.ExternalWaitContinuation {
		externalWaitID, externalWaitOwner = sourceCheckpoint.WaitID(), sourceCheckpoint.WaitOwner
		answeredEvent = mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: forkedSession.ID, QueueID: newQueueID, ExecutionID: newExecutionID, Status: TaskQueued})
	}
	if sourceCheckpoint.Wait == agentloop.ToolApprovalContinuation || pending.ApprovalDecision != "" {
		forkedCheckpoint.Wait = agentloop.ToolApprovalContinuation
		forkedCheckpoint.WaitOwner = newExecutionID
		forkedCheckpoint.State.ApprovalDecision = ""
	}
	snapshot, err := sessionSnapshot(forkedSession)
	if err != nil {
		return Session{}, err
	}
	forkedCheckpoint.Revision = 1
	payload, err := json.Marshal(forkedCheckpoint)
	if err != nil {
		return Session{}, err
	}
	var budgetReason string
	result, found, resultErr := c.queue.store.TurnResult(ctx, sessionID, pending.ExecutionID)
	if resultErr != nil {
		return Session{}, fmt.Errorf("read paused turn result: %w", resultErr)
	}
	if found {
		budgetReason = result.BudgetReason
	}
	event := Event{Kind: EventTaskFinished, SessionID: forkedSession.ID, QueueID: newQueueID, ExecutionID: newExecutionID,
		Status: TaskPaused, BudgetReason: BudgetReason(budgetReason)}
	if err := c.queue.store.ForkPausedTask(ctx, storage.PausedFork{
		Source:  storage.CheckpointRef{SessionID: sessionID, RunID: sourceRunID, ExecutionID: pending.ExecutionID, Revision: sourceCheckpoint.Revision},
		Session: snapshot, Checkpoint: storage.Checkpoint{RunID: newRunID, ExecutionID: newExecutionID, Revision: forkedCheckpoint.Revision, Payload: payload},
		TokenBudget: pending.Execution.TokenBudget, QueueID: newQueueID, ExternalWaitID: externalWaitID, ExternalWaitOwner: externalWaitOwner, AnsweredEvent: answeredEvent, Request: requestJSON, Event: mustMarshalEvent(event),
	}); err != nil {
		return Session{}, fmt.Errorf("fork paused task: %w", err)
	}
	return forkedSession, nil
}
