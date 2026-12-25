package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/storage"
)

type recoveryOptions struct {
	observed  *agentloop.Checkpoint
	answer    func(agentloop.Checkpoint, PermissionMode, *storage.ResumeAdmission) error
	wait      bool
	limit     PermissionMode
	execution []ExecutionOptions
}

func (c *Core) recoverSession(ctx context.Context, sessionID string, opts recoveryOptions) (TurnSubmission, <-chan error, error) {
	if c == nil || ctx == nil {
		return TurnSubmission{}, nil, errors.New("core and context are required")
	}
	if opts.answer != nil {
		cp, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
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
			done = c.tasks.runDone(opts.observed.State.ExecutionID)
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
	saved, err := c.getSession(ctx, sessionID)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	if link := saved.Delegation; link != nil {
		if ctx.Value(childKey{}) != *link {
			return TurnSubmission{}, nil, errManagedChild
		}
		permissionLimit, err = c.restrictResume(permissionLimit, saved.Settings.PermissionMode)
		if err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return TurnSubmission{}, nil, err
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return TurnSubmission{}, nil, errors.New("core is closed")
	}
	if _, err := c.sessions.Header(ctx, sessionID, c.workspace); err != nil {
		c.mu.Unlock()
		return TurnSubmission{}, nil, err
	}
	if c.tasks.running(sessionID) {
		c.mu.Unlock()
		return TurnSubmission{}, nil, ErrSessionBusy
	}
	c.mu.Unlock()
	var cp agentloop.Checkpoint
	if opts.observed != nil {
		cp = *opts.observed
	} else {
		cp, err = c.checkpoints.CheckpointForSession(ctx, sessionID)
	}
	if errors.Is(err, storage.ErrNotFound) || err == nil && cp.Completed {
		return TurnSubmission{}, nil, errors.New("no paused task exists in this session")
	}
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	pending := cp.State
	snap := c.currentConfig()
	if err = snap.validateResume(pending); err != nil {
		return TurnSubmission{}, nil, err
	}
	if err = c.extensions.checkTurn(ctx, sessionID, pending.Extensions); err != nil {
		return TurnSubmission{}, nil, err
	}
	if pending.ModelFailure != nil && time.Now().Before(pending.ModelFailure.RetryNotBefore) {
		return TurnSubmission{}, nil, ErrModelRetryNotReady
	}
	old, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, pending.ExecutionID)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	admission := storage.ResumeAdmission{Workspace: c.workspace, Wait: cp.Wait, Expected: storage.CheckpointRef{SessionID: sessionID, RunID: pending.RunID, ExecutionID: pending.ExecutionID, Revision: cp.Revision}}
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
	request.prepareResume(pending.Execution)
	if len(executionOverride) == 1 {
		request.Execution = mergeExecutionOptions(snap.executionDefaults, executionOverride[0])
	}
	permissionLimit, err = c.restrictResume(permissionLimit, request.PermissionLimit, pending.PermissionOverride, request.PermissionOverride)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	request.PermissionLimit = string(permissionLimit)
	if opts.answer != nil {
		if err = opts.answer(cp, permissionLimit, &admission); err != nil {
			return TurnSubmission{}, nil, err
		}
	} else if recovery, ok := checkpointModelRecovery(cp); ok {
		admission.Reply = &storage.ResumeInput{RunID: pending.RunID, InvocationID: recovery.InvocationID, CallID: recovery.CallID, Payload: json.RawMessage(`""`)}
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return TurnSubmission{}, nil, err
	}
	admission.Turn = storage.QueuedTurn{SessionID: sessionID, QueueID: queueID, ExecutionID: pending.ExecutionID, Request: encoded, Status: storage.QueuedTurnQueued}
	admission.Event = mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: sessionID, QueueID: queueID, ExecutionID: pending.ExecutionID, Status: TaskQueued})
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return TurnSubmission{}, nil, errCoreClosed
	}
	item, err := c.replies.AdmitResume(ctx, admission)
	if err != nil {
		c.mu.Unlock()
		return TurnSubmission{}, nil, err
	}
	c.notifyEventHub(sessionID)
	var waiter chan error
	if opts.wait {
		waiter = make(chan error, 1)
		c.tasks.registerWaiter(pending.ExecutionID, waiter)
	}
	c.mu.Unlock()
	c.scheduleQueueDrain(sessionID)
	return TurnSubmission{Status: SubmissionAccepted, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Position: item.Position}, waiter, nil
}

// hasAnsweredApproval matches durable answers to the current waiting invocation.
// Inputs for completed or superseded waits cannot wake a session.
func (c *Core) hasAnsweredApproval(ctx context.Context, sessionID string) (bool, error) {
	answers, err := c.replies.ResumeInputs(ctx, sessionID, c.checkpoints.CheckpointID(sessionID))
	if err != nil || len(answers) == 0 {
		return false, err
	}
	approvals, err := c.checkpoints.PendingToolApprovals(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, approval := range approvals {
		for _, answer := range answers {
			if answer.InvocationID == approval.InvocationID && answer.CallID == approval.CallID {
				return true, nil
			}
		}
	}
	externalWaits, err := c.checkpoints.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, wait := range externalWaits {
		for _, answer := range answers {
			if answer.InvocationID == wait.InvocationID && answer.CallID == wait.CallID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (c *Core) enqueueAnsweredApproval(ctx context.Context, sessionID string) error {
	leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
	if lockErr != nil {
		return lockErr
	}
	defer leave()
	ready, err := c.hasAnsweredApproval(ctx, sessionID)
	if err != nil || !ready {
		return err
	}
	queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(queued) == 0 || queued[0].Status != storage.QueuedTurnPaused {
		return nil
	}
	_, _, err = c.recoverSessionLocked(ctx, sessionID, recoveryOptions{})
	return err
}

func (c *Core) reconcileQueuedTurns(ctx context.Context, sessionID string, committed func(storage.QueuedTurn, runOutcome)) error {
	if err := c.cleanupTerminalRun(ctx, sessionID, ""); err != nil {
		return err
	}
	cp, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return err
	}
	found := err == nil
	var queued []storage.QueuedTurn
	if found {
		snapshot, err := c.queue.store.RecoverySnapshot(ctx, sessionID)
		if err != nil {
			return err
		}
		if err := verifyExecutionProjection(snapshot); err != nil {
			return err
		}
		queued = snapshot.Queue
	} else {
		queued, err = c.queue.store.QueuedTurns(ctx, sessionID)
		if err != nil {
			return err
		}
	}
	if found && cp.Completed {
		for _, item := range queued {
			if item.ExecutionID == cp.State.ExecutionID {
				outcome, err := c.checkpoints.completedOutcome(sessionID, cp.State, cp.Revision)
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
		durableApprovals, approvalErr := c.checkpoints.PendingToolApprovals(ctx, sessionID)
		if approvalErr != nil {
			return approvalErr
		}
		var approvals []ApprovalRequest
		for _, approval := range durableApprovals {
			approvals = append(approvals, approvalRequestFromPending(approval))
		}
		durableWaits, waitErr := c.checkpoints.PendingExternalWaits(ctx, sessionID)
		if waitErr != nil {
			return waitErr
		}
		var externalWaits []ExternalWaitInfo
		for _, wait := range durableWaits {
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
func verifyExecutionProjection(snapshot storage.RecoverySnapshot) error {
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
	view, err := replayUsage(snapshot.Usage)
	if err != nil {
		return err
	}
	var current usageView
	if err = json.Unmarshal(snapshot.Projection, &current); err != nil {
		return err
	}
	if !reflect.DeepEqual(view, current) {
		return errors.New("request log disagrees with usage projection")
	}
	return nil
}

func (c *Core) restrictResume(limit PermissionMode, modes ...string) (PermissionMode, error) {
	for _, mode := range modes {
		if mode == "" || mode == string(limit) {
			continue
		}
		if limit == "" {
			if err := c.validatePermissionOverride(mode); err != nil {
				return "", err
			}
			limit = PermissionMode(mode)
			continue
		}
		var err error
		limit, err = c.capPermissionMode(limit, PermissionMode(mode))
		if err != nil {
			return "", err
		}
	}
	return limit, nil
}
