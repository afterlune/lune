package runtime

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/storage"
)

func (c *Core) commitRunOutcome(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) error {
	if outcome.Status == TaskCancelled {
		// The worker claimed the parent before any additional inputs arrived.
		current, found, err := c.sessions.QueuedTurnByExecutionID(ctx, queued.SessionID, queued.ExecutionID)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("interrupted turn no longer exists")
		}
		if err := c.retainTurnInputs(ctx, current, &outcome); err != nil {
			return err
		}
	}
	if outcome.Status != TaskPaused {
		return c.commitQueuedTurn(ctx, queued, outcome.Status, outcome.Response, outcome.History, outcome.ModelContext, outcome.ContextKey, outcome.AgentContext, errorString(outcome.Err), outcome.ModelFailure)
	}
	state, _ := c.StateForSession(queued.SessionID)
	waitEvents := buildWaitEvents(queued.SessionID, state.TaskID, queued.ExecutionID, outcome.Approvals, outcome.SubagentDispatches, outcome.ExternalWaits)
	pauseTurn := len(outcome.Approvals) == 0 && len(outcome.SubagentDispatches) == 0 && len(outcome.ExternalWaits) > 0
	if pauseTurn {
		pauseTurn = false
		for _, w := range outcome.ExternalWaits {
			if w.PauseTurn {
				pauseTurn = true
				break
			}
		}
	}
	if len(waitEvents) > 0 && !pauseTurn {
		if _, err := c.sessions.SetQueuedTurnStatusWithEvent(ctx, queued.SessionID, queued.QueueID, storage.QueuedTurnPaused, mustMarshalEvent(waitEvents[0])); err != nil {
			return err
		}
		c.rememberQueuedTaskStatus(queued.SessionID, queued.ExecutionID, queued.QueueID, TaskPaused)
		c.notifyEventHub(queued.SessionID)
		for _, extra := range waitEvents[1:] {
			c.emitWithContext(ctx, extra)
		}
		return nil
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: state.TaskID, ExecutionID: queued.ExecutionID, QueueID: queued.QueueID, Status: TaskPaused, BudgetReason: outcome.BudgetReason, Err: errorString(outcome.Err), ContextWindow: state.ContextWindow, ModelProfile: state.ModelProfile, Provider: state.Provider, Model: state.Model}
	failure, err := c.modelFailureArtifact(ctx, queued.SessionID)
	if err != nil {
		return err
	}
	if _, err := c.sessions.PauseQueuedTurnWithReason(ctx, queued.SessionID, queued.QueueID, queued.ExecutionID, string(TaskPaused), string(outcome.BudgetReason), mustMarshalEvent(event), failure); err != nil {
		return err
	}
	c.rememberQueuedTaskStatus(queued.SessionID, queued.ExecutionID, queued.QueueID, TaskPaused)
	c.notifyEventHub(queued.SessionID)
	for _, extra := range waitEvents {
		c.emitWithContext(ctx, extra)
	}
	return nil
}

func (c *Core) commitQueuedTurn(ctx context.Context, queued storage.QueuedTurn, status TaskStatus, response, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage, taskError string, modelFailure *ModelFailure) error {
	taskState, ok := c.StateForSession(queued.SessionID)
	var taskID string
	if ok && taskState.ExecutionID == queued.ExecutionID {
		taskID = taskState.TaskID
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: taskID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: status, Err: taskError, ModelFailure: modelFailure}
	if _, err := c.sessions.CompleteQueuedTurn(ctx, queued.SessionID, queued.QueueID, queued.ExecutionID, string(status), response, history, modelContext, contextKey, mustMarshalEvent(event), agentContext); err != nil {
		return err
	}
	c.rememberQueuedTaskStatus(queued.SessionID, queued.ExecutionID, queued.QueueID, status)
	c.notifyEventHub(queued.SessionID)
	if err := c.runtime.DeleteCompletedRunForSession(ctx, queued.SessionID); err != nil {
		c.logger.Warn("delete completed graph checkpoint", "error", err)
	}
	if err := c.sessions.DeleteToolInvocationsForSession(ctx, queued.SessionID); err != nil {
		c.logger.Warn("delete completed tool invocation records", "error", err)
	}
	if err := c.sessions.DeleteExecutionTokenBudget(ctx, queued.ExecutionID); err != nil {
		c.logger.Warn("delete completed execution token budget", "error", err)
	}
	return nil
}

func (c *Core) rememberQueuedTaskStatus(sessionID, executionID, queueID string, status TaskStatus) {
	c.mu.Lock()
	state := c.activeTasks[sessionID]
	if state.ExecutionID != executionID {
		state = TaskState{SessionID: sessionID, ExecutionID: executionID, QueueID: queueID}
	}
	state.Status = status
	c.activeTasks[sessionID] = state
	c.active = state
	c.mu.Unlock()
}

// Keep the committed prefix and only user-authored inputs from the unfinished
// turn. Partial assistant output may contain unmatched tool calls.
func (c *Core) retainTurnInputs(ctx context.Context, queued storage.QueuedTurn, outcome *runOutcome) error {
	var request storedTurnRequest
	if err := json.Unmarshal(queued.Request, &request); err != nil {
		return err
	}
	saved, err := c.getSession(ctx, queued.SessionID)
	if err != nil {
		return err
	}
	var conversation agentgraph.ConversationState
	if len(saved.AgentContext) != 0 {
		if err := json.Unmarshal(saved.AgentContext, &conversation); err != nil {
			return err
		}
	}
	if queued.ExecutionID != "" && conversation.InterruptedExecution == queued.ExecutionID {
		outcome.History, outcome.ModelContext, outcome.ContextKey, outcome.AgentContext = saved.History, saved.ModelContext, saved.ModelContextKey, saved.AgentContext
		return nil
	}
	outcome.History, outcome.ModelContext, outcome.ContextKey = saved.History, saved.ModelContext, saved.ModelContextKey
	conversation.InterruptedExecution = queued.ExecutionID
	outcome.AgentContext, err = json.Marshal(conversation)
	if err != nil {
		return err
	}
	var users []model.InputItem
	collect := func(input *model.ResponseInput) {
		for _, item := range responseHistoryItems(input) {
			if msg, ok := item.(model.InputMessage); ok && msg.Role == model.RoleUser {
				users = append(users, msg)
			}
		}
	}
	if !request.AutomaticGoal && hasSessionHistory(request.Input) {
		input, err := model.NewResponseInput(request.Input)
		if err != nil {
			return err
		}
		collect(input)
	}
	seen := map[string]bool{queued.ExecutionID: true}
	for _, item := range request.Injected {
		if item.ExecutionID != "" && seen[item.ExecutionID] {
			continue
		}
		seen[item.ExecutionID] = true
		collect(&item.Input)
	}
	if len(users) == 0 {
		return nil
	}
	extend := func(raw json.RawMessage) (json.RawMessage, error) {
		var prefix model.ResponseInput
		if hasSessionHistory(raw) {
			if err := json.Unmarshal(raw, &prefix); err != nil {
				return nil, err
			}
		}
		return json.Marshal(model.NewResponseInputItems(append(responseHistoryItems(&prefix), users...)...))
	}
	outcome.History, err = extend(saved.History)
	if err != nil {
		return err
	}
	if hasSessionHistory(saved.ModelContext) {
		outcome.ModelContext, err = extend(saved.ModelContext)
		if err != nil {
			return err
		}
		outcome.ContextKey = saved.ModelContextKey
	}
	return nil
}

func buildWaitEvents(sessionID, taskID, executionID string, approvals []ApprovalRequest, dispatches []SubagentDispatchInfo, externalWaits []ExternalWaitInfo) []Event {
	total := len(approvals) + len(dispatches) + len(externalWaits)
	if total == 0 {
		return nil
	}
	events := make([]Event, 0, total)
	for _, item := range approvals {
		copied := cloneApproval(item)
		events = append(events, Event{
			Kind:        EventApprovalRequired,
			SessionID:   sessionID,
			TaskID:      taskID,
			ExecutionID: executionID,
			AgentID:     copied.AgentID,
			Approval:    &copied,
		})
	}
	for _, item := range dispatches {
		copied := cloneSubagentDispatchInfo(item)
		events = append(events, Event{
			Kind:             EventSubagentDispatchRequired,
			SessionID:        sessionID,
			TaskID:           taskID,
			ExecutionID:      executionID,
			AgentID:          copied.ParentAgentID,
			SubagentDispatch: &copied,
		})
	}
	for _, item := range externalWaits {
		copied := cloneExternalWaitInfo(item)
		events = append(events, Event{
			Kind:         EventExternalWaitRequired,
			SessionID:    sessionID,
			TaskID:       taskID,
			ExecutionID:  executionID,
			AgentID:      copied.AgentID,
			ExternalWait: &copied,
		})
	}
	return events
}
