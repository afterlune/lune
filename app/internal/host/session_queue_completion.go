package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) commitRunOutcome(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) error {
	if outcome.Status == TaskCancelled && !outcome.rejected {
		// The worker claimed the parent before any additional inputs arrived.
		current, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, queued.SessionID, queued.ExecutionID)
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
		return c.commitQueuedTurn(ctx, queued, outcome)
	}
	state, _ := c.StateForSession(queued.SessionID)
	waitEvents := buildWaitEvents(queued.SessionID, state.TaskID, queued.ExecutionID, outcome.Approvals, outcome.ExternalWaits)
	pauseTurn := len(outcome.Approvals) == 0 && len(outcome.ExternalWaits) > 0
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
		if _, err := c.queue.store.SetQueuedTurnStatusWithEvent(ctx, queued.SessionID, queued.QueueID, storage.QueuedTurnPaused, mustMarshalEvent(waitEvents[0])); err != nil {
			return err
		}
		c.publishQueuedStatus(queued, TaskPaused)
		for _, extra := range waitEvents[1:] {
			c.emitWithContext(ctx, extra)
		}
		return nil
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: state.TaskID, ExecutionID: queued.ExecutionID, QueueID: queued.QueueID, Status: TaskPaused, BudgetReason: outcome.BudgetReason, Err: errorString(outcome.Err), ContextWindow: state.ContextWindow, ModelProfile: state.ModelProfile, Provider: state.Provider, Model: state.Model}
	pending, _, err := c.pendingState(ctx, queued.SessionID)
	if err != nil {
		return err
	}
	if err := c.queue.persistPausedTurn(ctx, queued, event, pending); err != nil {
		return err
	}
	c.publishQueuedStatus(queued, TaskPaused)
	for _, extra := range waitEvents {
		c.emitWithContext(ctx, extra)
	}
	return nil
}

func encodeModelFailure(failure *ModelFailure) (json.RawMessage, error) {
	if failure == nil {
		return nil, nil
	}
	return json.Marshal(failure)
}

func (q *sessionQueue) persistPausedTurn(ctx context.Context, queued storage.QueuedTurn, event Event, state agentloop.State) error {
	if state.ExecutionID != "" && state.ExecutionID != queued.ExecutionID {
		return storage.ErrCheckpointConflict
	}
	failure, err := encodeModelFailure(state.ModelFailure)
	if err != nil {
		return err
	}
	_, err = q.store.PauseQueuedTurn(ctx, queued.SessionID, queued.QueueID, queued.ExecutionID, string(event.BudgetReason), mustMarshalEvent(event), failure)
	return err
}

func (c *Core) commitQueuedTurn(ctx context.Context, queued storage.QueuedTurn, outcome runOutcome) error {
	status := outcome.Status
	if status != TaskFailed {
		outcome.ModelFailure = nil
	}
	failure, err := encodeModelFailure(outcome.ModelFailure)
	if err != nil {
		return err
	}
	taskState, ok := c.StateForSession(queued.SessionID)
	var taskID string
	if ok && taskState.ExecutionID == queued.ExecutionID {
		taskID = taskState.TaskID
	}
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: taskID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: status, Err: errorString(outcome.Err), ModelFailure: outcome.ModelFailure}
	turn := storage.TurnCompletion{
		SessionID:    queued.SessionID,
		QueueID:      queued.QueueID,
		ExecutionID:  queued.ExecutionID,
		Status:       string(status),
		Response:     outcome.Response,
		ModelFailure: failure,
		History:      outcome.History,
		ModelContext: outcome.ModelContext,
		ContextKey:   outcome.ContextKey,
		Event:        mustMarshalEvent(event),
		AgentContext: outcome.AgentContext,
	}
	if err := c.queue.complete(ctx, turn, outcome, c.prepareFollowUp); err != nil {
		return err
	}
	c.publishQueuedStatus(queued, status)
	return nil
}

func (c *Core) publishQueuedStatus(queued storage.QueuedTurn, status TaskStatus) {
	c.mu.Lock()
	c.tasks.recordQueued(queued, status)
	c.mu.Unlock()
	c.notifyEventHub(queued.SessionID)
}

// Keep the committed prefix and only user-authored inputs from the unfinished
// turn. Partial assistant output may contain unmatched tool calls.
func (c *Core) retainTurnInputs(ctx context.Context, queued storage.QueuedTurn, outcome *runOutcome) error {
	request, err := decodeStoredTurnRequest(queued.Request)
	if err != nil {
		return err
	}
	saved, err := c.getSession(ctx, queued.SessionID)
	if err != nil {
		return err
	}
	var conversation agentloop.ConversationState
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
	if hasSessionHistory(request.Input) {
		input, err := modelruntime.NewResponseInput(request.Input)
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

func buildWaitEvents(sessionID, taskID, executionID string, approvals []ApprovalRequest, externalWaits []ExternalWaitInfo) []Event {
	total := len(approvals) + len(externalWaits)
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
