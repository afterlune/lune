package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/session"
	"github.com/afterlune/luneGraph/checkpoint"
)

func (c *Core) recoverSession(ctx context.Context, sessionID string, wait bool, executionOverride ...ExecutionOptions) (TurnSubmission, <-chan turnResult, error) {
	return c.recoverSessionWithPermissionLimit(ctx, sessionID, wait, "", executionOverride...)
}

func (c *Core) recoverSessionWithPermissionLimit(ctx context.Context, sessionID string, wait bool, permissionLimit PermissionMode, executionOverride ...ExecutionOptions) (TurnSubmission, <-chan turnResult, error) {
	if c == nil || ctx == nil {
		return TurnSubmission{}, nil, errors.New("core and context are required")
	}
	if permissionLimit != "" {
		if err := validatePermissionOverride(string(permissionLimit)); err != nil {
			return TurnSubmission{}, nil, err
		}
	}
	if err := lockContext(ctx, &c.queueMutationMu); err != nil {
		return TurnSubmission{}, nil, err
	}
	defer c.queueMutationMu.Unlock()
	return c.recoverSessionAdmittedWithPermissionLimit(c.withSessionLeaseContext(ctx, sessionID), sessionID, wait, permissionLimit, executionOverride...)
}

func (c *Core) recoverSessionAdmitted(ctx context.Context, sessionID string, wait bool, executionOverride ...ExecutionOptions) (TurnSubmission, <-chan turnResult, error) {
	return c.recoverSessionAdmittedWithPermissionLimit(ctx, sessionID, wait, "", executionOverride...)
}

func (c *Core) recoverSessionAdmittedWithPermissionLimit(ctx context.Context, sessionID string, wait bool, permissionLimit PermissionMode, executionOverride ...ExecutionOptions) (TurnSubmission, <-chan turnResult, error) {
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
	if _, err := c.GetSession(ctx, sessionID); err != nil {
		return TurnSubmission{}, nil, err
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return TurnSubmission{}, nil, errors.New("core is closed")
	}
	if _, err := c.sessions.Get(ctx, sessionID, c.workspace); err != nil {
		c.mu.Unlock()
		return TurnSubmission{}, nil, err
	}
	if c.sessionIsRunningLocked(sessionID) {
		c.mu.Unlock()
		return TurnSubmission{}, nil, ErrSessionBusy
	}
	pending, found, err := c.pendingState(ctx, sessionID)
	if err != nil {
		c.mu.Unlock()
		return TurnSubmission{}, nil, err
	}
	if !found {
		c.mu.Unlock()
		return TurnSubmission{}, nil, errors.New("no paused task exists in this session")
	}
	if pending.ExecutionID == "" {
		if pending.TaskSettingsVersion != agentgraph.CurrentTaskSettingsVersion {
			c.mu.Unlock()
			return TurnSubmission{}, nil, checkpointSettingsVersionError(pending.TaskSettingsVersion)
		}
		c.mu.Unlock()
		return TurnSubmission{}, nil, errors.New("paused task checkpoint is missing its execution identity; discard it and start a new task")
	}
	if pending.TaskSettingsVersion != agentgraph.CurrentTaskSettingsVersion {
		c.mu.Unlock()
		return TurnSubmission{}, nil, checkpointSettingsVersionError(pending.TaskSettingsVersion)
	}
	if pending.ModelFailure != nil && time.Now().Before(pending.ModelFailure.RetryNotBefore) {
		c.mu.Unlock()
		return TurnSubmission{}, nil, ErrModelRetryNotReady
	}
	if pending.ModelFailure != nil {
		if err := c.admitModelRecovery(ctx, sessionID); err != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, err
		}
	}
	if agentgraph.IsCommandCompletionWait(pending) {
		if err := c.admitCommandCompletionRecovery(ctx, sessionID); err != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, err
		}
	}
	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
	if err != nil {
		c.mu.Unlock()
		return TurnSubmission{}, nil, err
	}
	var item *session.QueuedTurn
	for i := range queued {
		if queued[i].ExecutionID == pending.ExecutionID {
			item = &queued[i]
			break
		}
	}
	if item == nil {
		queueID, idErr := newID()
		if idErr != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, idErr
		}
		resumeRequest := storedTurnRequest{Input: json.RawMessage("null"), Resume: true, GoalID: pending.GoalID, GoalRevision: pending.GoalRevision, AutomaticGoal: pending.AutomaticGoal, PermissionLimit: string(permissionLimit)}
		if len(executionOverride) == 1 {
			resumeRequest.Execution, resumeRequest.ExecutionOverride = executionOverride[0], true
		}
		request, _ := json.Marshal(resumeRequest)
		created, _, enqueueErr := c.sessions.EnqueueTurn(ctx, session.QueuedTurn{SessionID: sessionID, QueueID: queueID, Position: -1, ExecutionID: pending.ExecutionID, Request: request, Status: session.QueuedTurnQueued},
			mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: sessionID, ExecutionID: pending.ExecutionID, QueueID: queueID, Status: TaskQueued}))
		if enqueueErr != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, enqueueErr
		}
		item = &created
		c.notifyEventHub(sessionID)
	} else {
		var request storedTurnRequest
		if err := json.Unmarshal(item.Request, &request); err != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, fmt.Errorf("decode paused turn request: %w", err)
		}
		request.Resume = true
		if permissionLimit != "" && (request.PermissionLimit == "" || permissionModeRank(permissionLimit) < permissionModeRank(PermissionMode(request.PermissionLimit))) {
			request.PermissionLimit = string(permissionLimit)
		}
		if len(executionOverride) == 1 {
			request.Execution = executionOverride[0]
			request.ExecutionOverride = true
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, err
		}
		event := Event{Kind: EventTaskQueued, SessionID: sessionID, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Status: TaskQueued}
		if _, err := c.sessions.SetQueuedTurnWithEvent(ctx, sessionID, item.QueueID, session.QueuedTurnQueued, encoded, mustMarshalEvent(event)); err != nil {
			c.mu.Unlock()
			return TurnSubmission{}, nil, err
		}
		c.notifyEventHub(sessionID)
		item.Status, item.Request = session.QueuedTurnQueued, encoded
	}
	var waiter chan turnResult
	if wait {
		waiter = make(chan turnResult, 1)
		c.turnWaiters[pending.ExecutionID] = waiter
	}
	c.mu.Unlock()
	c.scheduleQueueDrain(sessionID)
	return TurnSubmission{Status: SubmissionAccepted, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Position: item.Position}, waiter, nil
}

// hasAnsweredApproval matches durable answers to the current waiting invocation.
// Inputs for completed or superseded waits cannot wake a session.
func (c *Core) hasAnsweredApproval(ctx context.Context, sessionID string) (bool, error) {
	answers, err := c.sessions.GraphResumeInputs(ctx, sessionID, c.runtime.CheckpointID(sessionID))
	if err != nil || len(answers) == 0 {
		return false, err
	}
	approvals, err := c.runtime.PendingToolApprovals(ctx, sessionID)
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
	dispatches, err := c.runtime.PendingSubagentDispatches(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, dispatch := range dispatches {
		for _, answer := range answers {
			if answer.InvocationID == dispatch.InvocationID && answer.CallID == dispatch.CallID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (c *Core) enqueueAnsweredApproval(ctx context.Context, sessionID string) error {
	if err := lockContext(ctx, &c.queueMutationMu); err != nil {
		return err
	}
	defer c.queueMutationMu.Unlock()
	ready, err := c.hasAnsweredApproval(ctx, sessionID)
	if err != nil || !ready {
		return err
	}
	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	if len(queued) == 0 || queued[0].Status != session.QueuedTurnPaused {
		return nil
	}
	_, _, err = c.recoverSessionAdmitted(ctx, sessionID, false)
	return err
}

func (c *Core) reconcileQueuedTurns(ctx context.Context, sessionID string) error {
	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	pending, found, err := c.readPendingState(ctx, sessionID, true)
	if err != nil {
		return err
	}
	for _, item := range queued {
		if item.Status != session.QueuedTurnActive {
			continue
		}
		completed, _, finalizeErr := c.completeQueuedTurnFromCheckpoint(ctx, item)
		if finalizeErr != nil {
			return finalizeErr
		}
		if completed {
			continue
		}
		if _, checkpointErr := c.runtime.CheckpointForSession(ctx, sessionID); errors.Is(checkpointErr, checkpoint.ErrNotFound) {
			if err := c.failQueuedTurn(ctx, item, errors.New("active task checkpoint is missing; refusing to replay a turn that may have completed tool side effects")); err != nil {
				return err
			}
			continue
		} else if checkpointErr != nil {
			return checkpointErr
		}
		status := session.QueuedTurnQueued
		event := Event{Kind: EventTaskQueued, SessionID: sessionID, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Status: TaskQueued}
		var approvals []ApprovalRequest
		var dispatches []SubagentDispatchInfo
		if found && pending.ExecutionID == item.ExecutionID {
			durableApprovals, approvalErr := c.runtime.PendingToolApprovals(ctx, sessionID)
			if approvalErr != nil {
				return approvalErr
			}
			if len(durableApprovals) > 0 {
				status = session.QueuedTurnPaused
				for _, approval := range durableApprovals {
					approvals = append(approvals, approvalRequestFromPending(approval))
				}
			} else {
				durableDispatches, dispatchErr := c.runtime.PendingSubagentDispatches(ctx, sessionID)
				if dispatchErr != nil {
					return dispatchErr
				}
				status = session.QueuedTurnPaused
				if len(durableDispatches) > 0 {
					for _, dispatch := range durableDispatches {
						dispatches = append(dispatches, subagentDispatchInfoFromPending(dispatch))
					}
				} else {
					event.Kind, event.Status = EventTaskFinished, TaskPaused
				}
			}
		}
		var updateErr error
		if len(approvals) > 0 {
			first := cloneApproval(approvals[0])
			firstEvent := Event{
				Kind:        EventApprovalRequired,
				SessionID:   sessionID,
				ExecutionID: item.ExecutionID,
				AgentID:     first.AgentID,
				Approval:    &first,
			}
			_, updateErr = c.sessions.SetQueuedTurnStatusWithEvent(ctx, sessionID, item.QueueID, session.QueuedTurnPaused, mustMarshalEvent(firstEvent))
		} else if len(dispatches) > 0 {
			first := cloneSubagentDispatchInfo(dispatches[0])
			firstEvent := Event{
				Kind:             EventSubagentDispatchRequired,
				SessionID:        sessionID,
				ExecutionID:      item.ExecutionID,
				AgentID:          first.ParentAgentID,
				SubagentDispatch: &first,
			}
			_, updateErr = c.sessions.SetQueuedTurnStatusWithEvent(ctx, sessionID, item.QueueID, session.QueuedTurnPaused, mustMarshalEvent(firstEvent))
		} else if status == session.QueuedTurnPaused {
			_, updateErr = c.sessions.PauseQueuedTurn(ctx, sessionID, item.QueueID, item.ExecutionID, string(TaskPaused), mustMarshalEvent(event))
		} else {
			_, updateErr = c.sessions.SetQueuedTurnStatusWithEvent(ctx, sessionID, item.QueueID, status, mustMarshalEvent(event))
		}
		if updateErr != nil {
			return updateErr
		}
		c.notifyEventHub(sessionID)
		for i := 1; i < len(approvals); i++ {
			extra := cloneApproval(approvals[i])
			c.emitWithContext(ctx, Event{
				Kind:        EventApprovalRequired,
				SessionID:   sessionID,
				ExecutionID: item.ExecutionID,
				AgentID:     extra.AgentID,
				Approval:    &extra,
			})
		}
		for i := 1; i < len(dispatches); i++ {
			extra := cloneSubagentDispatchInfo(dispatches[i])
			c.emitWithContext(ctx, Event{
				Kind:             EventSubagentDispatchRequired,
				SessionID:        sessionID,
				ExecutionID:      item.ExecutionID,
				AgentID:          extra.ParentAgentID,
				SubagentDispatch: &extra,
			})
		}
	}
	// A committed result may survive a crash that happened before checkpoint
	// deletion. It cannot be resumed and should not block the next turn.
	if completedCheckpoint, err := c.runtime.CheckpointForSession(ctx, sessionID); err == nil && completedCheckpoint.Completed {
		if err := c.runtime.DeleteCompletedRunForSession(ctx, sessionID); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, checkpoint.ErrNotFound) {
		return err
	}
	return nil
}

func (c *Core) completeQueuedTurnFromCheckpoint(ctx context.Context, queued session.QueuedTurn) (bool, json.RawMessage, error) {
	cp, err := c.runtime.CheckpointForSession(ctx, queued.SessionID)
	if errors.Is(err, checkpoint.ErrNotFound) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if !cp.Completed {
		return false, nil, nil
	}
	state := cp.Final
	if state != nil && state.ExecutionID != "" && state.ExecutionID != queued.ExecutionID {
		return false, nil, nil
	}
	status := TaskFailed
	var response, history, modelContext, agentContext json.RawMessage
	contextKey := ""
	if state != nil {
		agentContext, _ = json.Marshal(state.ConversationState())
		transcript := state.Transcript
		if transcript.Items == nil && transcript.Text == nil {
			transcript = state.History
		}
		history, err = json.Marshal(&transcript)
		if err != nil {
			return true, nil, fmt.Errorf("encode completed transcript: %w", err)
		}
		modelContext, err = json.Marshal(&state.History)
		if err != nil {
			return true, nil, fmt.Errorf("encode completed model context: %w", err)
		}
		if state.FinalResponse != nil && state.TaskError == "" && cp.Failure == nil {
			response, err = json.Marshal(state.FinalResponse)
			if err != nil {
				return true, nil, fmt.Errorf("encode completed turn response: %w", err)
			}
			status = TaskCompleted
		}
	}
	saved, err := c.getSession(ctx, queued.SessionID)
	if err != nil {
		return true, nil, err
	}
	contextKey = saved.ModelContextKey
	if state != nil && state.Provider != "" {
		if snap := c.currentConfig(); snap != nil && snap.models != nil {
			if providerConfig, ok := snap.models.ProviderConfig(state.Provider); ok {
				effectiveModel := state.Model
				if state.ModelOverride != "" {
					effectiveModel = state.ModelOverride
				}
				contextKey = modelContextKey(state.Provider, effectiveModel, providerConfig)
			}
		}
	}
	if state != nil && state.TaskError != "" {
		response = nil
	}
	if status != TaskCompleted {
		response = nil
	}
	taskError := ""
	var modelFailure *ModelFailure
	if state != nil {
		taskError = state.TaskError
		if status == TaskFailed && taskError != "" {
			modelFailure = state.ModelFailure
		}
	}
	if err := c.commitQueuedTurn(ctx, queued, status, response, history, modelContext, contextKey, agentContext, taskError, modelFailure); err != nil {
		return true, nil, err
	}
	return true, response, nil
}
