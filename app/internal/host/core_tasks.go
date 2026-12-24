package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// State returns the state last changed by any session. Use StateForSession or
// ActiveTasks when a Core is running multiple sessions concurrently.
func (c *Core) State() TaskState {
	if c == nil {
		return TaskState{Status: TaskFailed}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if state, ok := c.tasks.bySession[c.tasks.latest]; ok {
		return state
	}
	return TaskState{Status: TaskIdle}
}

// StateForSession returns the latest in-process observation, including finished work.
// Use SessionRuntime.State for the current session view.
func (c *Core) StateForSession(sessionID string) (TaskState, bool) {
	if c == nil || sessionID == "" {
		return TaskState{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.tasks.bySession[sessionID]
	return state, ok
}

// ActiveTasks returns currently running tasks in stable session ID order.
func (c *Core) ActiveTasks() []TaskState {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := make([]string, 0, len(c.tasks.bySession))
	for id, state := range c.tasks.bySession {
		if state.Status == TaskRunning {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	states := make([]TaskState, 0, len(ids))
	for _, id := range ids {
		states = append(states, c.tasks.bySession[id])
	}
	return states
}

func (t *taskTracker) anyRunning() bool {
	for _, state := range t.bySession {
		if state.Status == TaskRunning {
			return true
		}
	}
	return false
}

func (t *taskTracker) running(sessionID string) bool {
	return t.bySession[sessionID].Status == TaskRunning
}

func (t *taskTracker) record(state TaskState) {
	if t.bySession == nil {
		t.bySession = make(map[string]TaskState)
	}
	t.bySession[state.SessionID] = state
	t.latest = state.SessionID
}

func (t *taskTracker) releaseChild(link delegation) {
	state, ok := t.bySession[link.SessionID]
	if !ok || state.ExecutionID != link.ExecutionID || state.Status == TaskRunning {
		return
	}
	delete(t.bySession, link.SessionID)
	if t.latest == link.SessionID {
		t.latest = link.ParentSessionID
	}
}

func approvalRequestFromPending(pending storedApproval) ApprovalRequest {
	var grant *publictool.PathGrant
	if pending.PathGrant != nil {
		copyGrant := *pending.PathGrant
		grant = &copyGrant
	}
	return ApprovalRequest{
		TurnPermission:              PermissionMode(pending.PermissionMode),
		ID:                          pending.ID,
		AgentID:                     pending.AgentID,
		Tool:                        pending.Tool,
		Arguments:                   append(json.RawMessage(nil), pending.Arguments...),
		PathGrant:                   grant,
		Reason:                      pending.Reason,
		Fingerprint:                 pending.Fingerprint,
		RequireExplicitConfirmation: pending.RequireExplicitConfirmation,
	}
}

func (c *Core) resolveApprovalDecision(ctx context.Context, sessionID, id string, decision publictool.ApprovalDecision) error {
	if decision != publictool.ApprovalAllowOnce && decision != publictool.ApprovalAllowSession && decision != publictool.ApprovalDeny {
		return errors.New("invalid approval decision")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	saved, err := c.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return err
	}
	c.mu.Lock()
	pending, ok := c.approvals[id]
	if ok && pending.sessionID == sessionID {
		if pending.request.RequireExplicitConfirmation && decision == publictool.ApprovalAllowSession {
			c.mu.Unlock()
			return errors.New("explicit confirmation requires allow once or deny")
		}
		delete(c.approvals, id)
		c.mu.Unlock()
		if decision == publictool.ApprovalAllowSession && pending.request.PathGrant != nil {
			if err := c.addSessionPathGrant(ctx, sessionID, *pending.request.PathGrant); err != nil {
				pending.response <- publictool.ApprovalDeny
				return fmt.Errorf("save session path grant: %w", err)
			}
			if pending.pathGrants != nil {
				pending.pathGrants.Add(*pending.request.PathGrant)
			}
		}
		if decision == publictool.ApprovalAllowSession && pending.request.PathGrant == nil && pending.request.Tool != "" {
			item := publictool.SessionApproval{
				Tool:        pending.request.Tool,
				Arguments:   tool.NormalizeArguments(pending.request.Arguments),
				Fingerprint: pending.request.Fingerprint,
			}
			if err := c.addSessionApproval(ctx, sessionID, item); err != nil {
				pending.response <- publictool.ApprovalDeny
				return fmt.Errorf("save session approval: %w", err)
			}
			if pending.sessionApprovals != nil {
				pending.sessionApprovals.Add(item)
			}
		}
		pending.response <- decision
		return nil
	}
	c.mu.Unlock()

	durableApprovals, err := c.checkpoints.PendingToolApprovals(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("inspect pending tool approvals: %w", err)
	}
	var target storedApproval
	var found bool
	for _, candidate := range durableApprovals {
		if candidate.ID == id {
			target = candidate
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("approval request %q is no longer pending in this session", id)
	}
	var mutate func(json.RawMessage) (json.RawMessage, error)
	if decision == publictool.ApprovalAllowSession && target.RequireExplicitConfirmation {
		return errors.New("explicit confirmation requires allow once or deny")
	}
	if decision == publictool.ApprovalAllowSession {
		// The store invokes this only for the winning decision. A rejected or
		// repeated decision must not change the session's grants.
		mutate = func(previous json.RawMessage) (json.RawMessage, error) {
			var saved Session
			if err := json.Unmarshal(previous, &saved); err != nil {
				return nil, err
			}
			if target.PathGrant != nil {
				grant, err := canonicalSessionPathGrant(*target.PathGrant)
				if err != nil {
					return nil, err
				}
				grants := tool.NewSessionPathGrantStore(saved.PathGrants)
				grants.Add(grant)
				saved.PathGrants = grants.Snapshot()
			} else {
				approvals := tool.NewSessionApprovalStore(saved.Approvals)
				approvals.Add(publictool.SessionApproval{
					Tool: target.Tool, Arguments: tool.NormalizeArguments(target.Arguments),
					Fingerprint: target.Fingerprint,
				})
				saved.Approvals = approvals.Snapshot()
			}
			return json.Marshal(saved)
		}
	}
	payload, err := json.Marshal(agentloop.ToolApprovalResponse{Decision: decision})
	if err != nil {
		return err
	}
	input := storage.ResumeInput{
		RunID:        target.RunID,
		InvocationID: target.InvocationID,
		CallID:       target.CallID,
		Payload:      payload,
	}
	c.mu.Lock()
	state, known := c.tasks.bySession[sessionID]
	if known && state.Status == TaskRunning && state.ExecutionID != target.ExecutionID {
		c.mu.Unlock()
		return fmt.Errorf("approval request %q is no longer pending in this session", id)
	}
	_, err = c.replies.AdmitToolApproval(ctx, sessionID, c.workspace, target.ExecutionID, input, mutate)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.scheduleQueueDrain(sessionID)
	return nil
}

func (c *Core) beginTask(ctx context.Context, sessionID, queueID string, settings SessionSettings, profile model.ModelProfile, modelName string, taskOptions agentloop.TaskOptions, expectedUpdatedAt time.Time, cancel context.CancelFunc) (string, error) {
	if ctx == nil {
		return "", errors.New("context is nil")
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return "", errors.New("core is closed")
	}
	if c.tasks.running(sessionID) {
		c.mu.Unlock()
		return "", errors.New("a task is already running in this session")
	}
	if x := c.tasks.executions[taskOptions.ExecutionID]; x != nil && x.interrupted {
		c.mu.Unlock()
		return "", errors.Join(context.Canceled, errExecutionInterrupted)
	}
	if queueID == "" {
		queued, err := c.turns.QueuedTurns(ctx, sessionID)
		if err != nil {
			c.mu.Unlock()
			return "", err
		}
		if len(queued) > 0 {
			c.mu.Unlock()
			return "", ErrSessionBusy
		}
	}
	snapshot, err := c.sessions.Get(ctx, sessionID, c.workspace)
	if err != nil {
		c.mu.Unlock()
		return "", err
	}
	if !snapshot.UpdatedAt.Equal(expectedUpdatedAt) {
		c.mu.Unlock()
		return "", errors.New("session changed while preparing the task; retry with the latest session state")
	}
	id, err := newID()
	if err != nil {
		c.mu.Unlock()
		return "", err
	}
	state := TaskState{
		Status: TaskRunning, SessionID: sessionID, TaskID: id, ExecutionID: taskOptions.ExecutionID, QueueID: queueID, ContextWindow: taskOptions.ContextWindow,
		ReserveOutputTokens: taskOptions.ReserveOutputTokens, AutoCompact: taskOptions.AutoCompact,
		AutoCompactThreshold: taskOptions.AutoCompactThreshold, Goal: taskOptions.Goal, MaxToolRounds: taskOptions.MaxToolRounds,
		ModelOverride: taskOptions.Model,
		ModelProfile:  settings.ModelProfile, Provider: profile.Provider, Model: modelName,
		ReasoningEffort: settings.ReasoningEffort, Execution: coreExecutionOptions(taskOptions.Execution),
	}
	c.tasks.record(state)
	if c.tasks.steering == nil {
		c.tasks.steering = make(map[string]string)
	}
	c.tasks.steering[sessionID] = taskOptions.ExecutionID
	if cancel != nil {
		c.tasks.execution(taskOptions.ExecutionID).cancel = cancel
	}

	c.mu.Unlock()
	c.emitWithContext(ctx, Event{Kind: EventTaskStarted, TaskID: id, ExecutionID: taskOptions.ExecutionID, QueueID: queueID, SessionID: sessionID, Status: TaskRunning, ContextWindow: taskOptions.ContextWindow,
		ModelProfile: settings.ModelProfile, Provider: profile.Provider, Model: modelName})
	return id, nil
}

func (c *Core) endTask(sessionID, taskID string, cancel context.CancelFunc) {
	c.mu.Lock()
	state, ok := c.tasks.bySession[sessionID]
	if ok && state.TaskID == taskID {
		if x := c.tasks.executions[state.ExecutionID]; x != nil {
			x.cancel = nil
		}
		if c.tasks.steering[sessionID] == state.ExecutionID {
			delete(c.tasks.steering, sessionID)
		}

		if state.Status == TaskRunning && state.QueueID == "" {
			state.Status = TaskIdle
			c.tasks.record(state)

		}
	}
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Core) finishTaskState(sessionID string, status TaskStatus, err error) {
	c.mu.Lock()
	state := c.tasks.bySession[sessionID]
	state.SessionID = sessionID
	state.Status = status
	c.tasks.record(state)

	c.mu.Unlock()
	ctx := context.Background()
	event := Event{Kind: EventTaskFinished, TaskID: state.TaskID, ExecutionID: state.ExecutionID, QueueID: state.QueueID, SessionID: sessionID, Status: status,
		BudgetReason:  budgetReasonFromError(err),
		ContextWindow: state.ContextWindow, Err: errorString(err), ModelProfile: state.ModelProfile, Provider: state.Provider, Model: state.Model}
	if state.QueueID != "" {
		if status != TaskPaused {
			// The queue worker commits terminal state, result, conversation, and
			// event together after the loop has produced a durable checkpoint.
			return
		}
		persistErr := c.persistQueuedEvent(ctx, event, func(payload json.RawMessage) (int64, error) {
			modelFailure, failureErr := c.modelFailureArtifact(ctx, sessionID)
			if failureErr != nil {
				return 0, failureErr
			}
			return c.turns.PauseQueuedTurn(ctx, sessionID, state.QueueID, state.ExecutionID, string(event.BudgetReason), payload, modelFailure)
		})
		if persistErr != nil {
			c.logger.Warn("persist paused queued task", "error", persistErr)
		}
		return
	}
	c.emitWithContext(ctx, event)
}

func (c *Core) onToolEvent(event tool.ToolEvent) {
	kind := EventToolFinished
	if event.Started {
		kind = EventToolStarted
	}
	c.emitWithContext(event.Context, Event{Kind: kind, SessionID: event.SessionID, TaskID: event.TaskID, ExecutionID: event.ExecutionID, Tool: ToolCall{
		ExecutionID: event.ExecutionID, ID: event.CallID, InvocationID: event.InvocationID, AttemptID: event.AttemptID, AgentID: event.AgentID, Name: event.Name, Arguments: event.Arguments, Started: event.Started,
		Details: event.Details, Duration: event.Duration, Recovered: event.Recovered, Failed: event.Failed, Canceled: event.Canceled,
	}})
}

func (c *Core) onModelStreamForTask(state TaskState, agentID, agentName, profile, provider, modelID string, event model.ModelStreamEvent) {
	stream := &ModelStreamEvent{
		RequestID: event.RequestID, Purpose: event.Purpose, RequestAttempt: event.RequestAttempt,
		Type: string(event.Type), ItemID: event.ItemID, OutputIndex: event.OutputIndex,
		Delta: event.Delta,
	}
	if event.ToolCall != nil {
		stream.ToolCallID, stream.ToolName, stream.ToolArguments = event.ToolCall.CallID, event.ToolCall.Name, event.ToolCall.Arguments
	}
	c.emit(Event{
		Kind: EventModelStream, SessionID: state.SessionID, TaskID: state.TaskID, ExecutionID: state.ExecutionID,
		AgentID: agentID, AgentName: agentName, ModelProfile: profile, Provider: provider, Model: modelID,
		Stream: stream,
	})
}

func (c *Core) onAgentUsageContext(ctx context.Context, usage model.ResponseUsage, agentID, profile, provider, modelID string, estimatedInputTokens int64) {
	identity := publictool.CallIdentityFromContext(ctx)
	state, ok := c.StateForSession(identity.SessionID)
	if !ok {
		state = TaskState{SessionID: identity.SessionID, TaskID: identity.TaskID}
	}
	c.onAgentUsageForTask(state, usage, agentID, profile, provider, modelID, estimatedInputTokens, modelruntime.UsagePurposeFromContext(ctx), modelruntime.RequestTraceFromContext(ctx), modelruntime.UsageTimingFromContext(ctx))
}

func (c *Core) onAgentUsageForTask(state TaskState, usage model.ResponseUsage, agentID, profile, provider, modelID string, estimatedInputTokens int64, purpose UsagePurpose, trace modelruntime.RequestTrace, timing modelruntime.UsageTiming) {
	totalTokens := usage.TotalTokens
	if totalTokens <= 0 {
		totalTokens = usage.InputTokens + usage.OutputTokens
	}
	value := Usage{InputTokens: usage.InputTokens, InputTokensDetails: TokenInputDetails{
		CachedTokens: usage.InputTokensDetails.CachedTokens, CacheCreationTokens: usage.InputTokensDetails.CacheCreationTokens,
		CacheWriteTokens: usage.InputTokensDetails.CacheWriteTokens,
	},
		OutputTokens: usage.OutputTokens, OutputTokensDetails: TokenOutputDetails{ReasoningTokens: usage.OutputTokensDetails.ReasoningTokens}, TotalTokens: totalTokens}
	ctx := context.Background()
	contextWindow := state.ContextWindow
	if agentID != "" && agentID != "lead" {
		if snap := c.currentConfig(); snap != nil && snap.models != nil {
			if workerProfile, ok := snap.models.Profile(profile); ok {
				if workerProfile.ContextWindow > 0 {
					contextWindow = workerProfile.ContextWindow
				}
			}
		}
	}
	measured := requestTiming(timing)
	var speed GenerationMetrics
	if state.SessionID != "" {
		var err error
		speed, err = saveUsage(ctx, c.sessions, c.workspace, state.SessionID, UsageRecord{
			RequestID: trace.ID, RequestAttempt: trace.Attempt, RequestChanges: trace.Changes, ExecutionID: state.ExecutionID,
			AgentID: agentID, ModelProfile: profile, Provider: provider, Model: modelID, Usage: value, Purpose: purpose,
			ContextWindow: contextWindow, EstimatedInputTokens: estimatedInputTokensIfMissing(value.InputTokens, estimatedInputTokens), Timing: measured,
		})
		if err != nil {
			c.logger.Warn("persist token usage", "error", err)
		}
	}
	c.emitWithContext(ctx, Event{RequestID: trace.ID, RequestAttempt: trace.Attempt, RequestChanges: trace.Changes, Kind: EventUsage, SessionID: state.SessionID, TaskID: state.TaskID, ExecutionID: state.ExecutionID, Usage: value,
		AgentID: agentID, UsagePurpose: purpose, ModelProfile: profile, Provider: provider, Model: modelID, ContextWindow: contextWindow,
		EstimatedInputTokens: estimatedInputTokensIfMissing(value.InputTokens, estimatedInputTokens),
		RequestDurationMs:    measured.RequestDurationMs, Timing: measured, Speed: speed})
}

func (c *Core) requestApprovalDecision(ctx context.Context, request tool.PermissionRequest) publictool.ApprovalDecision {
	if ctx.Err() != nil {
		return publictool.ApprovalDeny
	}
	id, err := newID()
	if err != nil {
		return publictool.ApprovalDeny
	}
	response := make(chan publictool.ApprovalDecision, 1)
	identity := publictool.CallIdentityFromContext(ctx)
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return publictool.ApprovalDeny
	}
	var pathGrant *publictool.PathGrant
	if request.PathGrant != nil {
		grant := *request.PathGrant
		pathGrant = &grant
	}
	approval := ApprovalRequest{
		TurnPermission:              PermissionMode(tool.PermissionModeFromContext(ctx)),
		ID:                          id,
		AgentID:                     request.AgentID,
		Tool:                        request.Tool,
		Arguments:                   append(json.RawMessage(nil), request.Arguments...),
		PathGrant:                   pathGrant,
		Reason:                      request.Reason,
		Fingerprint:                 request.Fingerprint,
		RequireExplicitConfirmation: request.RequireExplicitConfirmation,
	}
	c.approvals[id] = pendingApproval{
		response:         response,
		request:          approval,
		pathGrants:       tool.SessionPathGrantStoreFromContext(ctx),
		sessionApprovals: tool.SessionApprovalStoreFromContext(ctx),
		sessionID:        identity.SessionID,
		taskID:           identity.TaskID,
		executionID:      identity.ExecutionID,
	}
	c.mu.Unlock()
	c.emitWithContext(ctx, Event{Kind: EventApprovalRequired, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID,
		AgentID: request.AgentID, Approval: &approval})
	select {
	case decision := <-response:
		return decision
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.approvals, id)
		c.mu.Unlock()
		c.emitWithContext(ctx, Event{Kind: EventApprovalCancelled, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID, ApprovalID: id})
		return publictool.ApprovalDeny
	}
}
