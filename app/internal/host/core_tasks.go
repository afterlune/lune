package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// runningTask returns only the instance owned by this process. Queue and
// checkpoint state belong to SessionRuntime, previous outcomes to receipts.
func (c *Core) runningTask(sessionID string) (TaskState, bool) {
	if c == nil || sessionID == "" {
		return TaskState{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tasks.state(sessionID)
}

// ActiveTasks returns currently running tasks in stable session ID order.
func (c *Core) ActiveTasks() []TaskState {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tasks.active()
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
	return c.resolveApprovalLimited(ctx, sessionID, id, decision, "")
}

func (c *Core) resolveApprovalLimited(ctx context.Context, sessionID, id string, decision publictool.ApprovalDecision, limit PermissionMode) error {
	if limit != "" {
		if err := c.validatePermissionOverride(string(limit)); err != nil {
			return err
		}
	}
	if decision != publictool.ApprovalAllowOnce && decision != publictool.ApprovalAllowSession && decision != publictool.ApprovalDeny {
		return errors.New("invalid approval decision")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	saved, err := c.sessionHeader(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := c.verifySessionWorkspaceIdentity(saved); err != nil {
		return err
	}
	c.mu.Lock()
	owner := c.tasks.ensure(sessionID)
	pending, ok := owner.approvals[id]
	if ok && pending.identity.SessionID == sessionID {
		if pending.request.RequireExplicitConfirmation && decision == publictool.ApprovalAllowSession {
			c.mu.Unlock()
			return errors.New("explicit confirmation requires allow once or deny")
		}
		if decision != publictool.ApprovalDeny && limit != "" {
			c.mu.Unlock()
			mode, err := c.restrictPermissions(limit, string(pending.request.TurnPermission))
			if err != nil {
				return err
			}
			// A live call already owns its execution context. Unlike a
			// durable wait, it cannot be relaunched in a narrower sandbox.
			if mode != pending.request.TurnPermission {
				return errors.New("live tool call exceeds the current permission limit")
			}
			_, err = c.recheckApproval(ctx, saved, pending.identity, pending.request, mode, decision)
			if err != nil {
				return err
			}
			c.mu.Lock()
			if owner.approvals[id].response != pending.response {
				c.mu.Unlock()
				return errors.New("approval is no longer pending")
			}
		}
		delete(owner.approvals, id)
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

	_, _, err = c.recoverSession(ctx, sessionID, recoveryOptions{limit: limit, answer: func(cp checkpointSummary, mode PermissionMode, a *storage.ResumeAdmission) error {
		approvals := checkpointApprovals(cp)
		if len(approvals) != 1 || approvals[0].ID != id {
			return fmt.Errorf("approval request %q is no longer pending in this session", id)
		}
		target := approvals[0]
		if decision == publictool.ApprovalAllowSession && target.RequireExplicitConfirmation {
			return errors.New("explicit confirmation requires allow once or deny")
		}
		// The same mode may now resolve to a different tool, owner, or
		// permission class. Verify before consuming the wait or saving a grant.
		if decision != publictool.ApprovalDeny {
			identity := publictool.CallIdentity{SessionID: saved.ID, ExecutionID: target.ExecutionID, RunID: target.RunID, AgentID: target.AgentID, ModelProfile: cp.State.ModelProfile, InvocationID: cp.State.PendingInvocationID()}
			checkCtx := ext.WithTurnState(ctx, cp.State.Extensions)
			checkCtx = publictool.WithNoInteractiveDecisions(checkCtx, cp.State.NoInteractiveDecisions)
			fp, err := c.recheckApproval(checkCtx, saved, identity, approvalRequestFromPending(target), mode, decision)
			if err != nil {
				return err
			}
			target.Fingerprint = fp
		}
		if decision == publictool.ApprovalAllowSession {
			// The store invokes this only for the winning decision. A rejected or
			// repeated decision must not change the session's grants.
			a.Grant = func(previous json.RawMessage) (json.RawMessage, error) {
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
		payload, err := json.Marshal(agentloop.ToolApprovalResponse{Decision: decision, Fingerprint: target.Fingerprint})
		if err != nil {
			return err
		}
		a.Reply = &storage.ResumeInput{RunID: target.RunID, InvocationID: target.InvocationID, CallID: target.CallID, Payload: payload}
		return nil
	}})
	return err
}

func (c *Core) recheckApproval(ctx context.Context, saved Session, identity publictool.CallIdentity, req ApprovalRequest, mode PermissionMode, decision publictool.ApprovalDecision) (string, error) {
	identity.PermissionMode = string(mode)
	ctx = publictool.WithCallIdentity(ctx, identity)
	ctx = model.WithAgentID(ctx, req.AgentID)
	ctx = tool.WithSessionPathGrantStore(ctx, tool.NewSessionPathGrantStore(saved.PathGrants))
	ctx = tool.WithSessionApprovalStore(ctx, tool.NewSessionApprovalStore(saved.Approvals))
	return c.registry.RecheckApproval(ctx, string(req.TurnPermission), string(mode), tool.PreapprovedRequest{Decision: decision, Tool: req.Tool, Arguments: req.Arguments, Fingerprint: req.Fingerprint, PathGrant: req.PathGrant}, req.RequireExplicitConfirmation)
}

func (c *Core) beginTask(ctx context.Context, queueID string, setup *taskRunSetup, cancel context.CancelFunc) (TaskState, error) {
	sessionID, taskOptions, settings, profile, modelName := setup.saved.ID, setup.taskOptions, setup.settings, setup.profile, setup.effectiveModel
	if ctx == nil {
		return TaskState{}, errors.New("context is nil")
	}
	leave, err := c.queue.inboxes.enter(ctx, sessionID)
	if err != nil {
		return TaskState{}, err
	}
	defer func() {
		if leave != nil {
			leave()
		}
	}()
	if queueID == "" && !setup.retryCompaction {
		queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
		if err != nil {
			return TaskState{}, err
		}
		if len(queued) > 0 {
			return TaskState{}, ErrSessionBusy
		}
	}
	snapshot, err := c.sessions.Header(ctx, sessionID, c.workspace)
	if err != nil {
		return TaskState{}, err
	}
	if !snapshot.UpdatedAt.Equal(setup.saved.UpdatedAt) {
		return TaskState{}, errors.New("session changed while preparing the task; retry with the latest session state")
	}
	id, err := newID()
	if err != nil {
		return TaskState{}, err
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return TaskState{}, errors.New("core is closed")
	}
	if c.tasks.running(sessionID) {
		c.mu.Unlock()
		return TaskState{}, errors.New("a task is already running in this session")
	}
	if c.tasks.byID[sessionID].interrupted(taskOptions.ExecutionID) {
		c.mu.Unlock()
		return TaskState{}, errors.Join(context.Canceled, errExecutionInterrupted)
	}
	state := TaskState{
		delegation: setup.saved.Delegation,
		Status:     TaskRunning, SessionID: sessionID, TaskID: id, ExecutionID: taskOptions.ExecutionID, QueueID: queueID, ContextWindow: taskOptions.ContextWindow,
		MaxOutputTokens: taskOptions.MaxOutputTokens, ReserveOutputTokens: taskOptions.ReserveOutputTokens, AutoCompact: taskOptions.AutoCompact,
		AutoCompactThreshold: taskOptions.AutoCompactThreshold, Goal: taskOptions.Goal, MaxToolRounds: taskOptions.MaxToolRounds,
		ModelOverride: taskOptions.Model,
		ModelProfile:  settings.ModelProfile, Provider: profile.Provider, Model: modelName,
		ReasoningEffort: settings.ReasoningEffort, Execution: ExecutionOptions(taskOptions.Execution),
	}
	c.tasks.start(state, cancel)
	c.mu.Unlock()
	leave()
	leave = nil
	c.emitWithContext(ctx, Event{Kind: EventTaskStarted, TaskID: id, ExecutionID: taskOptions.ExecutionID, QueueID: queueID, SessionID: sessionID, Status: TaskRunning, ContextWindow: taskOptions.ContextWindow,
		ModelProfile: settings.ModelProfile, Provider: profile.Provider, Model: modelName})
	return state, nil
}

func (c *Core) endTask(sessionID, taskID string, cancel context.CancelFunc) {
	c.mu.Lock()
	c.tasks.end(sessionID, taskID)
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Core) onToolEvent(event tool.ToolEvent) {
	kind := EventToolFinished
	if event.Started {
		kind = EventToolStarted
	}
	var status CommandStatus
	var exitCode *int
	if event.Details != nil && event.Details.Command != nil {
		status = event.Details.Command.Command.Status
		exitCode = event.Details.Command.Command.ExitCode
	}
	e := Event{Kind: kind, AgentID: event.AgentID, CommandStatus: status, CommandExitCode: exitCode, SessionID: event.SessionID, TaskID: event.TaskID, ExecutionID: event.ExecutionID, Tool: ToolCall{
		ExecutionID: event.ExecutionID, ID: event.CallID, InvocationID: event.InvocationID, AttemptID: event.AttemptID, AgentID: event.AgentID, Name: event.Name, Arguments: event.Arguments, Started: event.Started,
		Details: event.Details, Duration: event.Duration, Recovered: event.Recovered, Failed: event.Failed, Canceled: event.Canceled,
	}}
	if !event.Started {
		if event.Context != nil {
			if pending, ok := event.Context.Value(toolFinishKey{}).(*Event); ok && pending.Tool.InvocationID == event.InvocationID {
				*pending = e
				return
			}
		}
		e.Tool.Failed = e.ToolFailed()
		switch {
		case event.Canceled || status == CommandCancelled:
			e.Tool.Outcome = model.OutcomeCancelled
		case e.Tool.Failed:
			e.Tool.Outcome = model.OutcomeFailure
		default:
			e.Tool.Outcome = model.OutcomeSuccess
		}
	}
	c.emitWithContext(event.Context, e)
}

func (c *Core) onModelStreamForTask(state TaskState, agentID, agentName, profile, provider, modelID string, event model.ModelStreamEvent) {
	if link := state.delegation; link != nil && event.Type == model.ModelStreamTextDelta {
		if root, ok := c.runningTask(link.RootSessionID); ok && root.ExecutionID == link.RootExecutionID {
			c.publishLiveEvent(Event{Kind: EventModelStream, SessionID: root.SessionID, TaskID: root.TaskID, ExecutionID: root.ExecutionID, AgentID: link.AgentID, ModelProfile: profile, Model: modelID, Stream: &ModelStreamEvent{Type: string(event.Type), Delta: event.Delta, RequestID: event.RequestID, RequestAttempt: event.RequestAttempt}})
		}
	}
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
	state, ok := c.runningTask(identity.SessionID)
	if !ok || identity.TaskID != "" && identity.TaskID != state.TaskID {
		state = TaskState{SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID}
	}
	c.onAgentUsageForTask(state, usageObservation{usage: usage, modelName: modelID, estimate: estimatedInputTokens}, agentID, profile, provider, modelruntime.UsagePurposeFromContext(ctx), modelruntime.RequestTraceFromContext(ctx), modelruntime.UsageTimingFromContext(ctx), 0)
}

func (c *Core) onAgentUsageForTask(state TaskState, o usageObservation, agentID, profile, provider string, purpose UsagePurpose, trace modelruntime.RequestTrace, timing modelruntime.UsageTiming, overrideWindow int64) {
	usage := o.usage
	totalTokens := usage.TotalTokens
	if totalTokens <= 0 {
		totalTokens = usage.InputTokens + usage.OutputTokens
	}
	value := Usage{InputTokens: usage.InputTokens, InputTokensDetails: TokenInputDetails{
		CacheReported: usage.InputTokensDetails.HasCacheRead(), CachedTokens: usage.InputTokensDetails.CachedTokens, CacheCreationTokens: usage.InputTokensDetails.CacheCreationTokens,
		CacheWriteTokens: usage.InputTokensDetails.CacheWriteTokens,
	},
		OutputTokens: usage.OutputTokens, OutputTokensDetails: TokenOutputDetails{ReasoningTokens: usage.OutputTokensDetails.ReasoningTokens}, TotalTokens: totalTokens}
	ctx := context.Background()
	contextWindow := state.ContextWindow
	if overrideWindow > 0 {
		contextWindow = overrideWindow
	} else if agentID != "" && agentID != "lead" {
		if snap := c.currentConfig(); snap != nil && snap.models != nil {
			if workerProfile, ok := snap.models.Profile(profile); ok {
				if workerProfile.ContextWindow > 0 {
					contextWindow = workerProfile.ContextWindow
				}
			}
		}
	}
	measured := requestTiming(timing)
	if state.SessionID == "" {
		return
	}
	if trace.ID == "" {
		trace.ID = rand.Text()
	}
	record := UsageRecord{
		Prefix: o.prefix, Failed: o.failed, Unsent: o.unsent,
		TaskID: state.TaskID, ExecutionID: state.ExecutionID, AgentID: agentID,
		RequestID: trace.ID, RequestAttempt: trace.Attempt, RequestChanges: trace.Changes,
		ModelProfile: profile, Provider: provider, Model: o.modelName, Usage: value, Purpose: purpose,
		MaxOutputTokens: o.outputLimit, ReasoningEffort: state.ReasoningEffort, ContextWindow: contextWindow, EstimatedInputTokens: estimatedInputTokensIfMissing(value.InputTokens, o.estimate),
		Timing: measured,
	}
	if o.manual != nil {
		if err := o.manual.record(ctx, record, o); err != nil {
			o.manual.err = err
		}
	}
	if err := c.persistUsage(ctx, state.SessionID, record, o.reservationID); err != nil {
		if o.manual != nil {
			o.manual.err = err
		}
		c.logger.Warn("persist token usage", "error", err)
	}
}

// Retry only the idempotent usage transaction, never the provider request.
func (c *Core) persistUsage(ctx context.Context, id string, record UsageRecord, reservation int64) error {
	if _, err := saveUsage(ctx, c.sessions, c.workspace, id, record, reservation); err != nil {
		if _, err = saveUsage(ctx, c.sessions, c.workspace, id, record, reservation); err != nil {
			return err
		}
	}
	c.notifyEventHub(id)
	return nil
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
		TurnPermission:              PermissionMode(publictool.PermissionModeFromContext(ctx)),
		ID:                          id,
		AgentID:                     request.AgentID,
		Tool:                        request.Tool,
		Arguments:                   append(json.RawMessage(nil), request.Arguments...),
		PathGrant:                   pathGrant,
		Reason:                      request.Reason,
		Fingerprint:                 request.Fingerprint,
		RequireExplicitConfirmation: request.RequireExplicitConfirmation,
	}
	owner := c.tasks.ensure(identity.SessionID)
	if owner.approvals == nil {
		owner.approvals = make(map[string]pendingApproval)
	}
	owner.approvals[id] = pendingApproval{
		response:         response,
		request:          approval,
		pathGrants:       tool.SessionPathGrantStoreFromContext(ctx),
		sessionApprovals: tool.SessionApprovalStoreFromContext(ctx),
		identity:         identity,
	}
	c.mu.Unlock()
	c.emitWithContext(ctx, Event{Kind: EventApprovalRequired, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID,
		AgentID: request.AgentID, Approval: &approval})
	select {
	case decision := <-response:
		return decision
	case <-ctx.Done():
		c.mu.Lock()
		delete(owner.approvals, id)
		c.mu.Unlock()
		c.emitWithContext(ctx, Event{Kind: EventApprovalCancelled, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID, ApprovalID: id})
		return publictool.ApprovalDeny
	}
}
