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

type recoveryOptions struct {
	mode      string
	automatic bool
	observed  *checkpointSummary
	answer    func(checkpointSummary, PermissionMode, *storage.ResumeAdmission) error
	wait      bool
	limit     PermissionMode
	execution []ExecutionOptions
}

func (c *Core) recoverSession(ctx context.Context, sessionID string, opts recoveryOptions) (TurnSubmission, <-chan error, error) {
	if c == nil || ctx == nil {
		return TurnSubmission{}, nil, errors.New("core and context are required")
	}
	if opts.answer != nil {
		cp, err := c.checkpoints.summaryFor(ctx, sessionID)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		opts.observed = &cp
	}
	// An interactive wait is visible before the worker has published the
	// pause. Never hold the inbox while waiting for that worker to finish.
	for {
		leave, err := c.queue.inboxes.enter(ctx, sessionID)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		var done <-chan struct{}
		if opts.observed != nil {
			c.mu.RLock()
			done = c.tasks.byID[sessionID].runDone(opts.observed.State.ExecutionID)
			c.mu.RUnlock()
		}
		if done == nil {
			defer leave()
			break
		}
		leave()
		select {
		case <-done:
		case <-ctx.Done():
			return TurnSubmission{}, nil, ctx.Err()
		}
	}
	return c.recoverSessionLocked(ctx, sessionID, opts)
}

// recoverSessionLocked requires the session inbox.
func (c *Core) recoverSessionLocked(ctx context.Context, sessionID string, opts recoveryOptions) (TurnSubmission, <-chan error, error) {
	permissionLimit, executionOverride := opts.limit, opts.execution
	if permissionLimit != "" {
		if err := c.validatePermissionOverride(string(permissionLimit)); err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if c == nil || ctx == nil || sessionID == "" {
		return TurnSubmission{}, nil, errors.New("core, context, and session id are required")
	}
	if len(executionOverride) > 1 {
		return TurnSubmission{}, nil, errors.New("at most one execution options override may be supplied")
	}
	if len(executionOverride) == 1 {
		if err := validateExecutionOptions(executionOverride[0]); err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	saved, err := c.sessionHeader(ctx, sessionID)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	if link := saved.Delegation; link != nil {
		if ctx.Value(childKey{}) != *link {
			return TurnSubmission{}, nil, errManagedChild
		}
		permissionLimit, err = c.restrictPermissions(permissionLimit, saved.Settings.PermissionMode)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return TurnSubmission{}, nil, err
	}
	// The inbox excludes deletion from the header read through admission.
	if closed, running, _ := c.sessionActivity(sessionID); closed {
		return TurnSubmission{}, nil, errCoreClosed
	} else if running {
		return TurnSubmission{}, nil, ErrSessionBusy
	}
	var cp checkpointSummary
	if opts.observed != nil {
		cp = *opts.observed
	} else {
		cp, err = c.checkpoints.summaryFor(ctx, sessionID)
	}
	if errors.Is(err, storage.ErrNotFound) || err == nil && cp.Completed {
		return TurnSubmission{}, nil, errors.New("no paused task exists in this session")
	}
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	pending := cp.State.State
	snap := c.currentConfig()
	if err = snap.validateResume(pending); err != nil {
		return TurnSubmission{}, nil, err
	}
	if err = c.extensions.checkTurn(ctx, sessionID, pending.Extensions); err != nil {
		return TurnSubmission{}, nil, err
	}
	if f := pending.ModelFailure; f != nil && (time.Now().Before(f.ServerUntil) || !f.Automatic && time.Now().Before(f.RetryNotBefore)) {
		return TurnSubmission{}, nil, ErrModelRetryNotReady
	}
	old, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, pending.ExecutionID)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	// Another client or timer may have already admitted this exact wait.
	// Never overwrite its queued policy or announce a second admission.
	if cp.Wait == agentloop.ModelRecoveryContinuation && found && old.Status != storage.QueuedTurnPaused {
		return TurnSubmission{}, nil, storage.ErrCheckpointConflict
	}
	var admission storage.ResumeAdmission
	request := storedTurnRequest{Input: json.RawMessage("null")}
	queueID := old.QueueID
	if found {
		admission.Previous = &old
		request, err = decodeStoredTurnRequest(old.Request)
		if err != nil {
			return TurnSubmission{}, nil, fmt.Errorf("decode paused turn request: %w", err)
		}
	} else {
		queueID, err = newID()
		if err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if opts.automatic && (cp.Wait != agentloop.ModelRecoveryContinuation || !found || old.Status != storage.QueuedTurnPaused || !c.retryDue(sessionID, request.RetryAt) || pending.ModelFailure == nil || !pending.ModelFailure.Automatic) {
		return TurnSubmission{}, nil, storage.ErrCheckpointConflict
	}
	request.RetryAt = time.Time{}
	request.NetworkBinding = ""
	request.prepareResume(pending.Execution)
	if opts.mode != "" && c.durableRecovery {
		request.Execution.Recovery = opts.mode
		request.Execution.RecoverySource = "task"
	}
	if len(executionOverride) == 1 {
		mode, source := request.Execution.Recovery, request.Execution.RecoverySource
		request.Execution = mergeExecutionOptions(snap.executionDefaults, executionOverride[0])
		request.Execution.Recovery, request.Execution.RecoverySource = mode, source
	}
	permissionLimit, err = c.limitAnalysis(saved, permissionLimit)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	permissionLimit, err = c.restrictPermissions(permissionLimit, request.PermissionLimit, pending.PermissionOverride, request.PermissionOverride)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	request.PermissionLimit = string(permissionLimit)
	if opts.answer != nil {
		if err = opts.answer(cp, permissionLimit, &admission); err != nil {
			return TurnSubmission{}, nil, err
		}
	} else if recovery, ok := checkpointModelRecovery(cp); ok {
		// An interrupted retry may still have its unconsumed signal.
		existing, err := c.pendingReply(ctx, sessionID, &cp)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
		if existing == nil {
			admission.Reply = &storage.ResumeInput{RunID: pending.RunID, InvocationID: recovery.InvocationID, CallID: recovery.CallID, Payload: json.RawMessage(`""`)}
		}
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	admission.Turn = storage.QueuedTurn{SessionID: sessionID, QueueID: queueID, ExecutionID: pending.ExecutionID, Request: encoded, Status: storage.QueuedTurnQueued}
	if err := c.beginOperation(); err != nil {
		return TurnSubmission{}, nil, err
	}
	defer c.sessionOps.Done()
	item, err := c.storeResume(ctx, cp, admission)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	c.cancelRecoveryTimer(sessionID)
	c.notifyEventHub(sessionID)
	var waiter chan error
	if opts.wait {
		waiter = make(chan error, 1)
		c.registerWaiter(sessionID, pending.ExecutionID, waiter)
	}
	c.scheduleQueueDrain(sessionID)
	return TurnSubmission{PermissionMode: permissionLimit, Status: SubmissionAccepted, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Position: item.Position}, waiter, nil
}

func (c *Core) storeResume(ctx context.Context, cp checkpointSummary, a storage.ResumeAdmission) (storage.QueuedTurn, error) {
	q := a.Turn
	a.Workspace = c.workspace
	a.Wait = cp.Wait
	a.Expected = storage.CheckpointRef{SessionID: q.SessionID, RunID: cp.State.RunID, ExecutionID: cp.State.ExecutionID, Revision: cp.Revision}
	a.Event = mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: q.SessionID, QueueID: q.QueueID, ExecutionID: q.ExecutionID, Status: TaskQueued})
	return c.replies.AdmitResume(ctx, a)
}

func (c *Core) reconcileQueuedTurns(ctx context.Context, sessionID string, committed func(storage.QueuedTurn, runOutcome)) error {
	snapshot, err := c.queue.store.RecoverySnapshot(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := verifyExecutionProjection(snapshot); err != nil {
		return fmt.Errorf("session integrity check failed: %w", err)
	}
	if err := c.cleanupTerminalRun(ctx, sessionID, ""); err != nil {
		return err
	}
	cp, err := c.checkpoints.summaryFor(ctx, sessionID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	found := err == nil
	queued := snapshot.Queue
	if found && cp.Completed {
		for _, item := range queued {
			if item.ExecutionID == cp.State.ExecutionID {
				full, err := agentloop.LoadExecution(ctx, c.checkpoints.Checkpoints, c.checkpoints.CheckpointID(sessionID))
				if err != nil {
					return err
				}
				if !full.Completed || full.State.ExecutionID != item.ExecutionID || full.Revision != cp.Revision {
					return storage.ErrCheckpointConflict
				}
				outcome, err := c.checkpoints.completedOutcome(sessionID, full.State, full.Revision)
				if err != nil {
					return err
				}
				if err := c.commitRunOutcome(ctx, item, outcome); err != nil {
					return err
				}
				committed(item, outcome)
				return c.cleanupTerminalRun(ctx, sessionID, item.ExecutionID)
			}
		}
		return errors.New("completed checkpoint has neither a matching turn nor a terminal receipt")
	}
	// Only the owner, under the transition lock, may classify an abandoned invocation.
	if found && !cp.Completed {
		if _, err := c.executionRecoveries(ctx, sessionID, cp.State.ExecutionID, "", true); err != nil {
			return err
		}
	}
	for _, item := range queued {
		if item.Status != storage.QueuedTurnActive {
			continue
		}
		if !found {
			if err := c.failQueuedTurn(ctx, item, errors.New("active task checkpoint is missing; refusing to replay a turn that may have completed tool side effects")); err != nil {
				return err
			}
			continue
		}
		if cp.State.ExecutionID != item.ExecutionID {
			return storage.ErrCheckpointConflict
		}
		// A reply and its queue row commit together. Only an abandoned
		// claim can need a wakeup. A paused row may have been explicitly
		// stopped after admission, even if the reply is still unconsumed.
		reply, err := c.pendingReply(ctx, sessionID, &cp)
		if err != nil {
			return err
		}
		if reply != nil {
			next := item
			next.Status = storage.QueuedTurnQueued
			if _, err = c.storeResume(ctx, cp, storage.ResumeAdmission{Previous: &item, Turn: next}); err != nil {
				return err
			}
			c.notifyEventHub(sessionID)
			continue
		}
		var approvals []ApprovalRequest
		for _, approval := range checkpointApprovals(cp) {
			approvals = append(approvals, approvalRequestFromPending(approval))
		}
		var externalWaits []ExternalWaitInfo
		for _, wait := range checkpointWaits(cp) {
			externalWaits = append(externalWaits, externalWaitInfoFromPending(wait))
		}
		outcome := runOutcome{
			Status: TaskPaused, Approvals: approvals, ExternalWaits: externalWaits,
			extensions: cp.State.Extensions, permissionMode: cp.State.PermissionOverride, noInteractive: cp.State.NoInteractiveDecisions,
		}
		if cp.Wait == agentloop.TokenBudgetContinuation {
			outcome.BudgetReason = BudgetMaxTokens
		}
		if err := c.commitRunOutcome(ctx, item, outcome); err != nil {
			return err
		}
		committed(item, outcome)
	}
	return nil
}

// The session transition gate protects takeover, but admission can still
// commit. Compare only values read from the same store snapshot.
func verifyReceipts(snapshot storage.RecoverySnapshot) error {
	queue := snapshot.Queue
	states, err := storage.ProjectExecutions(snapshot.Records)
	if err != nil {
		return err
	}
	for _, q := range queue {
		if storage.IsTerminal(q.Status) || states[q.ExecutionID] != q.Status {
			return fmt.Errorf("execution log disagrees with queue for %q", q.ExecutionID)
		}
		delete(states, q.ExecutionID)
	}
	for exec, status := range snapshot.Terminal {
		if !storage.IsTerminal(status) || states[exec] != status {
			return fmt.Errorf("execution log disagrees with terminal receipt for %q", exec)
		}
		delete(states, exec)
	}
	for exec, status := range states {
		if !storage.IsTerminal(status) {
			return fmt.Errorf("missing queue entry for execution %q", exec)
		}
		return fmt.Errorf("missing terminal receipt for execution %q", exec)
	}
	return nil
}
