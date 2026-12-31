package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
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
	state := c.claimedTask(queued)
	waitEvents := buildWaitEvents(queued.SessionID, state.TaskID, queued.ExecutionID, outcome.Approvals, outcome.ExternalWaits)
	pause := storage.TurnPause{SessionID: queued.SessionID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Interactive: len(waitEvents) > 0}
	if len(outcome.Approvals) == 0 {
		for _, w := range outcome.ExternalWaits {
			if w.PauseTurn {
				pause.Interactive = false
				break
			}
		}
	}
	if !pause.Interactive {
		pending, _, err := c.pendingState(ctx, queued.SessionID)
		if err != nil {
			return err
		}
		if pending.ExecutionID != "" && pending.ExecutionID != queued.ExecutionID {
			return storage.ErrCheckpointConflict
		}
		if f := pending.ModelFailure; f != nil && f.Automatic && !outcome.rejected && queued.Status == storage.QueuedTurnActive && outcome.BudgetReason == "" && c.durableRecovery {
			req, err := decodeStoredTurnRequest(queued.Request)
			if err != nil {
				return err
			}
			req.RetryAt = f.RetryNotBefore
			if f.Unsent && f.ServerUntil.IsZero() {
				req.NetworkBinding = req.ModelBinding
			}
			pause.Interactive = true
			pause.Previous = &queued
			pause.Request, err = json.Marshal(req)
			if err != nil {
				return err
			}
			pause.Events = []json.RawMessage{mustMarshalEvent(Event{Kind: EventModelRecoveryRequired, SessionID: queued.SessionID, ExecutionID: queued.ExecutionID, TaskID: state.TaskID, Status: TaskPaused, ModelFailure: f})}
			if err = c.queue.store.PauseQueuedTurn(ctx, pause); err != nil {
				return err
			}
			c.releaseClaim(queued.SessionID, state.TaskID)
			return nil
		}
		pause.ModelFailure, err = encodeModelFailure(pending.ModelFailure)
		if err != nil {
			return err
		}
		pause.BudgetReason = string(outcome.BudgetReason)
		pause.Events = append(pause.Events, mustMarshalEvent(Event{
			Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: state.TaskID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID,
			Status: TaskPaused, BudgetReason: outcome.BudgetReason, Err: errorString(outcome.Err), ContextWindow: state.ContextWindow,
			ModelProfile: state.ModelProfile, Provider: state.Provider, Model: state.Model,
		}))
	}
	for _, event := range waitEvents {
		pause.Events = append(pause.Events, mustMarshalEvent(event))
	}
	if err := c.queue.store.PauseQueuedTurn(ctx, pause); err != nil {
		return err
	}
	c.releaseClaim(queued.SessionID, state.TaskID)
	return nil
}

func encodeModelFailure(failure *ModelFailure) (json.RawMessage, error) {
	if failure == nil {
		return nil, nil
	}
	return json.Marshal(failure)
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
	taskID := c.claimedTask(queued).TaskID
	event := Event{Kind: EventTaskFinished, SessionID: queued.SessionID, TaskID: taskID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: status, Err: errorString(outcome.Err), ModelFailure: outcome.ModelFailure}
	turn := storage.TurnCompletion{
		Conversation: outcome.conversation,
		SessionID:    queued.SessionID,
		QueueID:      queued.QueueID,
		ExecutionID:  queued.ExecutionID,
		Status:       string(status),
		Response:     outcome.Response,
		ModelFailure: failure,
		History:      outcome.History,
		Origins:      outcome.Origins,
		ModelContext: outcome.ModelContext,
		ContextKey:   outcome.ContextKey,
		Event:        mustMarshalEvent(event),
		AgentContext: outcome.AgentContext,
	}
	if err := c.queue.complete(ctx, turn, outcome, c.prepareFollowUp); err != nil {
		return err
	}
	c.releaseClaim(queued.SessionID, taskID)
	return nil
}

func (c *Core) claimedTask(q storage.QueuedTurn) TaskState {
	state, ok := c.runningTask(q.SessionID)
	if !ok || state.QueueID != q.QueueID || state.ExecutionID != q.ExecutionID {
		return TaskState{}
	}
	return state
}

// Recovery can reuse an execution and queue ID. Only the task ID identifies
// the attempt whose live state and answer preview may be released.
func (c *Core) releaseClaim(sessionID, taskID string) {
	if taskID != "" {
		c.mu.Lock()
		c.tasks.byID[sessionID].clearTask(taskID)
		c.mu.Unlock()
	}
	if hub := c.existingEventHub(sessionID); hub != nil {
		if taskID != "" {
			hub.clearAnswer(taskID)
		}
		hub.notifyDurable()
	}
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
	outcome.conversation = nil
	outcome.Origins = saved.Origins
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
	var additions []storage.Origin
	collect := func(input *model.ResponseInput, id string) {
		start := len(users)
		for _, item := range responseHistoryItems(input) {
			if msg, ok := item.(model.InputMessage); ok && msg.Role == model.RoleUser {
				users = append(users, msg)
			}
		}
		if len(users) > start {
			additions = append(additions, storage.Origin{Start: start, Count: len(users) - start, ExecutionID: queued.ExecutionID, InputID: id})
		}
	}
	if contextengine.HasHistory(request.Input) {
		input, err := modelruntime.NewResponseInput(request.Input)
		if err != nil {
			return err
		}
		collect(input, queued.ExecutionID)
	}
	seen := map[string]bool{queued.ExecutionID: true}
	for _, item := range request.Injected {
		if item.ExecutionID != "" && seen[item.ExecutionID] {
			continue
		}
		seen[item.ExecutionID] = true
		collect(&item.Input, item.ExecutionID)
	}
	if len(users) == 0 {
		return nil
	}
	extend := func(raw json.RawMessage) (json.RawMessage, error) {
		var prefix model.ResponseInput
		if contextengine.HasHistory(raw) {
			if err := json.Unmarshal(raw, &prefix); err != nil {
				return nil, err
			}
		}
		return json.Marshal(model.NewResponseInputItems(append(responseHistoryItems(&prefix), users...)...))
	}
	var prefix model.ResponseInput
	if contextengine.HasHistory(saved.History) {
		if err := json.Unmarshal(saved.History, &prefix); err != nil {
			return err
		}
	}
	for _, origin := range additions {
		origin.Start += prefix.ItemCount()
		outcome.Origins = append(outcome.Origins, origin)
	}
	outcome.History, err = extend(saved.History)
	if err != nil {
		return err
	}
	if contextengine.HasHistory(saved.ModelContext) {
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
		var call ToolCall
		if copied.ToolInvocationID != "" {
			call = ToolCall{InvocationID: copied.ToolInvocationID, ID: copied.ToolCallID, Name: copied.Tool, AgentID: copied.AgentID, Outcome: model.OutcomeWaiting}
		}
		events = append(events, Event{
			Kind:         EventExternalWaitRequired,
			SessionID:    sessionID,
			TaskID:       taskID,
			ExecutionID:  executionID,
			AgentID:      copied.AgentID,
			ExternalWait: &copied, Tool: call,
		})
	}
	return events
}
