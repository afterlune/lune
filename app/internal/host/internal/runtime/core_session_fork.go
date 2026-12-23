package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return Session{}, errors.New("core is closed")
	}
	if c.sessionIsRunningLocked(sessionID) {
		return Session{}, errors.New("cannot fork a session while its task is running")
	}
	saved, err := c.GetSession(ctx, sessionID)
	if err == nil {
		err = c.checkForkChildren(ctx, saved)
	}
	if err != nil {
		return Session{}, err
	}
	forked, err := c.createSession(ctx, saved.History, saved.Settings)
	if err != nil {
		return Session{}, err
	}
	lease, err := c.acquireSessionLock(forked.ID)
	if err != nil {
		_, cleanupErr := c.sessions.Delete(context.WithoutCancel(ctx), forked.ID, c.workspace)
		return Session{}, errors.Join(err, cleanupErr)
	}
	defer lease.Close()
	_, cancelFork := bindExecutionLease(ctx, lease)
	defer cancelFork()
	return forked, nil
}

// ForkPausedTask clones a paused, nonterminal task checkpoint into a sibling
// session. The fork is created paused; opening its session runtime starts the
// normal queue drain, which resumes it immediately when the cloned receipts
// already answer the pending wait.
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
	c.runtimeConfigMu.RLock()
	defer c.runtimeConfigMu.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return Session{}, errors.New("core is closed")
	}
	if c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] {
		return Session{}, errors.New("cannot fork a task while its session is running")
	}

	saved, err := c.GetSession(ctx, sessionID)
	if err == nil {
		err = c.checkForkChildren(ctx, saved)
	}
	if err != nil {
		return Session{}, err
	}
	sourceRunID := c.runtime.CheckpointID(sessionID)
	sourceCheckpoint, err := c.checkpoints.Load(ctx, sourceRunID)
	if err != nil {
		return Session{}, fmt.Errorf("load paused task checkpoint: %w", err)
	}
	if sourceCheckpoint.Completed {
		return Session{}, errors.New("cannot fork a completed task")
	}
	pending := sourceCheckpoint.State
	if pending.ExecutionID == "" || pending.TaskSettingsVersion != agentloop.CurrentTaskSettingsVersion {
		return Session{}, errors.New("session does not contain a forkable paused task")
	}
	queuedTurns, err := c.sessions.QueuedTurns(ctx, sessionID)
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
	if turnRequest.ExecutionOverride {
		pending.Execution = agentExecutionOptions(turnRequest.Execution)
	}
	turnRequest.Resume = true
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
	forkedSession, err := c.createSession(ctx, saved.History, saved.Settings)
	if err != nil {
		return Session{}, err
	}
	forkLease, err := c.acquireSessionLock(forkedSession.ID)
	if err != nil {
		_, cleanupErr := c.sessions.Delete(context.WithoutCancel(ctx), forkedSession.ID, c.workspace)
		return Session{}, errors.Join(err, cleanupErr)
	}
	defer forkLease.Close()
	forkCtx, cancelFork := bindExecutionLease(ctx, forkLease)
	defer cancelFork()
	newRunID := c.runtime.CheckpointID(forkedSession.ID)
	rollback := func(cause error) (Session, error) {
		cause = errors.Join(cause, c.sessions.DeleteExecutionTokenBudget(context.WithoutCancel(forkCtx), newExecutionID))
		if deleteErr := c.checkpoints.Delete(context.WithoutCancel(forkCtx), newRunID); deleteErr != nil && !errors.Is(deleteErr, storage.ErrNotFound) {
			cause = errors.Join(cause, deleteErr)
		}
		cause = errors.Join(cause, c.sessions.DeleteToolInvocationsForSession(context.WithoutCancel(forkCtx), forkedSession.ID))
		cause = errors.Join(cause, c.sessions.DeleteResumeInputs(context.WithoutCancel(forkCtx), forkedSession.ID, newRunID))
		if _, deleteErr := c.sessions.Delete(context.WithoutCancel(forkCtx), forkedSession.ID, c.workspace); deleteErr != nil {
			cause = errors.Join(cause, deleteErr)
		}
		return Session{}, cause
	}
	forkedCheckpoint := sourceCheckpoint
	forkedCheckpoint.State = agentloop.RekeyForkState(pending, newRunID, newExecutionID)
	// An approval may already have moved from the inbox into the checkpoint.
	// Neither form authorizes a different session.
	var externalWaitID string
	if sourceCheckpoint.Wait == agentloop.ExternalWaitContinuation {
		externalWaitID = sourceCheckpoint.WaitID()
	}
	if sourceCheckpoint.Wait == agentloop.ToolApprovalContinuation || pending.ApprovalDecisionReady {
		forkedCheckpoint.Wait = agentloop.ToolApprovalContinuation
		forkedCheckpoint.WaitOwner = newExecutionID
		forkedCheckpoint.State.ApprovalDecision = ""
		forkedCheckpoint.State.ApprovalDecisionReady = false
	}
	if err := c.checkpoints.Create(forkCtx, forkedCheckpoint); err != nil {
		return rollback(fmt.Errorf("save forked task checkpoint: %w", err))
	}
	if err := c.sessions.SetExecutionTokenBudget(forkCtx, forkedSession.ID, newExecutionID, pending.Execution.TokenBudget); err != nil {
		return rollback(fmt.Errorf("initialize forked task token budget: %w", err))
	}
	var budgetReason string
	result, found, resultErr := c.sessions.TurnResult(ctx, sessionID, pending.ExecutionID)
	if resultErr != nil {
		return rollback(fmt.Errorf("read paused turn result: %w", resultErr))
	}
	if found {
		budgetReason = result.BudgetReason
	}
	event := Event{Kind: EventTaskFinished, SessionID: forkedSession.ID, QueueID: newQueueID, ExecutionID: newExecutionID,
		Status: TaskPaused, BudgetReason: BudgetReason(budgetReason)}
	if err := c.sessions.ForkPausedTask(ctx, sessionID, sourceRunID, pending.ExecutionID, forkedSession.ID, newRunID,
		newExecutionID, newQueueID, externalWaitID, requestJSON, mustMarshalEvent(event)); err != nil {
		return rollback(fmt.Errorf("copy paused task receipts: %w", err))
	}
	return forkedSession, nil
}
