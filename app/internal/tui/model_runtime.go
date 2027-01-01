package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
)

// bindSessionRuntime loads a complete replacement snapshot before switching session state.
func (m *tuiModel) bindSessionRuntime(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	if m.client == nil {
		return fmt.Errorf("core client is unavailable")
	}
	if err := m.flushQuestionDraft(ctx); err != nil {
		return fmt.Errorf("save question draft before switching sessions: %w", err)
	}
	rt, err := m.client.OpenSessionRuntime(ctx, sessionID)
	if errors.Is(err, core.ErrSessionInUse) {
		snapshot, err := m.client.CommittedView(ctx, sessionID)
		if err != nil {
			return err
		}
		if m.run.runtimeCancel != nil {
			m.run.runtimeCancel()
		}
		if m.runtime != nil {
			if err := m.runtime.Close(ctx); err != nil {
				return err
			}
		}
		m.replaceSessionBinding()
		m.resetSessionState()
		m.runtime = nil
		m.sessionID = sessionID
		m.showCommitted(snapshot)
		return nil
	}
	if err != nil {
		return err
	}
	keepRuntime := false
	defer func() {
		if !keepRuntime {
			_ = rt.Close(context.Background())
		}
	}()
	snapshot, err := rt.View(ctx)
	if err != nil {
		return err
	}
	if m.run.runtimeCancel != nil {
		m.run.runtimeCancel()
		m.run.runtimeCancel = nil
	}
	m.replaceSessionBinding()
	if m.runtime != nil {
		// A failed close must not abort the switch: the model would otherwise stay
		// bound to a closed runtime with no way back.
		if err := m.runtime.Close(context.Background()); err != nil {
			slog.Warn("close previous session runtime", "error", err)
		}
	}
	m.resetSessionState()
	m.runtime = rt
	keepRuntime = true
	m.sessionID = sessionID
	m.currentModel = m.client.ModelForSession(ctx, sessionID)
	m.applySessionView(snapshot)
	// Remember the last opened non-analysis session so /new inherits its preferences
	// (never permissions).
	if snapshot.Session.Analysis == nil {
		savedSettings := snapshot.Session.Settings
		m.remember(func(p settings.WorkspaceDefaults) error { return p.RememberSession(savedSettings) })
	}
	m.updateLayout()
	return nil
}

func (m *tuiModel) applySessionView(snapshot core.SessionView) {
	m.run.lastEventCursor = snapshot.Cursor
	m.run.resumedExecution = snapshot.State.Task.ExecutionID
	m.loadTimeline(snapshot.Session, snapshot.Entries)
	m.restoreRuntimeSnapshot(snapshot.State)
	m.applyPendingRequests(snapshot.Pending)
	m.applyDraft(snapshot.Draft)
}

func (m *tuiModel) applyDraft(draft *core.AnswerDraft) {
	if draft == nil || draft.ExecutionID != m.run.runningExecution || (m.run.streamID == draft.ID && m.run.streamSequence >= draft.Sequence) {
		return
	}
	m.resetStreamReveal()
	m.run.resetStream()
	m.run.streamID, m.run.streamSequence = draft.ID, draft.Sequence
	m.run.appendStreamDelta(draft.Text)
	m.view.invalidateLive()
}

// beginSessionRestore freezes footer metrics and transcript rebuilds until the
// runtime's durable event replay for this session settles.
func (m *tuiModel) beginSessionRestore() {
	m.run.beginRestore()
}

// finishSessionRestore re-syncs live state from Core and re-renders the transcript
// once replay settles, using the latest persisted usage snapshot as the baseline.
func (m *tuiModel) finishSessionRestore() {
	if !m.run.finishRestore() {
		return
	}
	if m.runtime != nil {
		if v, err := m.runtime.View(context.Background()); err == nil {
			if !m.run.processing && !m.hasPausedTask() {
				m.restoreRuntimeSnapshot(v.State)
			}
			m.applyPendingRequests(v.Pending)
			m.applyDraft(v.Draft)
			m.applyUsageSnapshot(v.Session)
		}
	} else if m.client != nil && m.sessionID != "" {
		if saved, err := m.client.GetSession(context.Background(), m.sessionID); err == nil {
			m.applyUsageSnapshot(saved)
		}
	}
	m.selectMainSpeed()
	m.refreshViewportContent()
	m.updateLayout()
}

func (m *tuiModel) applyUsageSnapshot(saved core.Session) {
	m.usage.applyTotals(saved.SessionUsage)
	m.usage.clearLastRequest()

	if len(saved.AgentUsage) > 0 {
		for agentID, totals := range saved.AgentUsage {
			stats := m.ensureAgentMetrics(agentID)
			stats.loadSpeeds(totals)
			stats.applyTotals(totals)

		}
	} else if m.usage.seededSessionUsage {
		stats := m.ensureAgentMetrics("lead")
		stats.applyTotals(saved.SessionUsage)
	}

	if saved.ContextEstimate > 0 {
		m.usage.estimatedInputTokens = saved.ContextEstimate
		m.restoreCompactedMetrics(saved.ContextEstimate)
		return
	}
	last, hasLast := latestLeadUsageRecord(saved.UsageRequests)
	if hasLast {
		resolved := m.resolvedWindow(saved.Settings)
		window := int64(0)
		switch {
		case m.run.processing && m.run.taskSnapshot.ContextWindow > 0:
			window = m.run.taskSnapshot.ContextWindow
		case resolved > 0:
			window = resolved
		default:
			window = last.ContextWindow
		}
		m.usage.applyLeadRequest(last.Usage,
			last.EstimatedInputTokens, window, last.RequestID, last.RequestAttempt, last.RequestChanges)
		stats := m.ensureAgentMetrics("lead")
		stats.ContextInputTokens = last.Usage.InputTokens
		if stats.ContextInputTokens <= 0 {
			stats.ContextInputTokens = last.EstimatedInputTokens
		}
		stats.EstimatedInputTokens = last.EstimatedInputTokens
		m.applyAgentModelContext(stats, last.ModelProfile, last.ContextWindow)
	}
}

// ensureSession creates the draft session on first use so launching the TUI or
// running /new never persists an empty session.
func (m *tuiModel) ensureSession(ctx context.Context) error {
	if m.sessionID != "" {
		return nil
	}
	if m.client == nil {
		return fmt.Errorf("core client is unavailable")
	}

	permission, planPermission := m.permissionMode, m.planPermission

	draft, err := m.draftSettings()
	if err != nil {
		return err
	}
	created, err := m.client.CreateSessionWithSettings(ctx, json.RawMessage("null"), draft)
	if err != nil {
		return fmt.Errorf("apply session model settings: %w", err)
	}
	if m.pendingTitle != "" {
		if err := m.client.SetSessionTitle(ctx, created.ID, m.pendingTitle); err != nil {
			_ = m.client.DeleteSession(ctx, created.ID)
			return fmt.Errorf("apply session title: %w", err)
		}
	}
	if err := m.bindSessionRuntime(ctx, created.ID); err != nil {
		_ = m.client.DeleteSession(ctx, created.ID)
		return err
	}
	m.permissionMode, m.planPermission = permission, planPermission
	m.pendingTitle = ""
	m.refreshViewportContent()
	return nil
}

func (m *tuiModel) draftSettings() (core.SessionSettings, error) {
	var next core.SessionSettings
	next.Recovery = m.recoveryMode
	if m.currentModelProfile != "" {
		next.ModelProfile = m.currentModelProfile
	}
	next.ReasoningEffort = m.reasoningEffort
	next.FastMode = m.fastMode
	next.ContextWindow = cloneInt64Ptr(m.sessionContextWindow)
	next.MaxOutputTokens = cloneInt64Ptr(m.sessionMaxOutputTokens)
	next.ReserveOutputTokens = cloneInt64Ptr(m.sessionReserveOutput)
	next.AutoCompact = cloneBoolPtr(m.sessionAutoCompact)
	next.AutoCompactThreshold = cloneFloat64Ptr(m.sessionAutoCompactThreshold)
	if m.pendingPlanPermission != "" {
		var err error
		next.Extensions, err = workflowplan.SetPreferredPermissionMode(next.Extensions, m.pendingPlanPermission)
		if err != nil {
			return next, err
		}
	}
	if m.pendingPermission != "" {
		next.PermissionMode = string(m.pendingPermission)
	}
	if err := subagent.SetOrchestratorOnSession(&next, m.orchestrator); err != nil {
		return next, err
	}
	return next, nil
}

func (m *tuiModel) restoreControlView(view core.SessionView) {
	m.restoreRuntimeSnapshot(view.State)
	m.applyPendingRequests(view.Pending)
}

func (m *tuiModel) restoreRuntimeSnapshot(state core.RuntimeState) {
	m.refreshGoal()
	m.reconcileQueue(state, "")
	m.pausedCheckpoint = nil
	m.run.restoreFrom(state.Task)
	contextWindowKnown := state.Task.ContextWindow > 0 || state.Task.TaskID != ""
	switch state.Task.Status {
	case core.TaskRunning, core.TaskQueued:
		if contextWindowKnown {
			m.usage.setContextWindow(state.Task.ContextWindow)
		}
	case core.TaskPaused:
		if contextWindowKnown {
			m.usage.setContextWindow(state.Task.ContextWindow)
		}
		m.pausedCheckpoint = &PausedCheckpoint{ExecutionID: state.Task.ExecutionID}
	}
}

func (m *tuiModel) autoRetrying() bool { return m.activeRecovery != nil && m.activeRecovery.Automatic }
func (m *tuiModel) hasPausedTask() bool {
	return m.pausedCheckpoint != nil || m.activeRecovery != nil || m.activeToolRecovery != nil
}

// checkPendingState queries Core for any pending user questions or approvals.
func (m *tuiModel) checkPendingState(ctx context.Context) {
	if m.runtime == nil {
		return
	}
	reqs, err := m.runtime.PendingRequests(ctx)
	if err != nil {
		slog.Warn("inspect pending task decisions", "error", err)
		return
	}
	m.applyPendingRequests(reqs)
}

func (m *tuiModel) applyPendingRequests(reqs []core.PendingRequest) {
	var foundQuestion *askuser.Request
	var foundApproval *core.ApprovalRequest
	var foundRecovery *core.PendingModelRecovery
	var foundToolRecovery *core.ToolRecoveryRequest
	for _, req := range reqs {
		if req.Kind == core.PendingExternalWaitRequest && req.ExternalWait != nil && req.ExternalWait.Kind == askuser.WaitKind && foundQuestion == nil {
			if parsed, ok := askuser.RequestFromExternalWait(*req.ExternalWait); ok {
				parsed = m.askUserManager().WithDraft(context.Background(), m.sessionID, parsed)
				if m.run.questionSubmissions[m.questionKey(parsed)] == 0 {
					foundQuestion = &parsed
				}
			}
		}
		if req.Kind == core.PendingApproval && req.Approval != nil && foundApproval == nil {
			foundApproval = req.Approval
		}
		if req.Kind == core.PendingModelRecoveryRequest && req.ModelRecovery != nil && foundRecovery == nil {
			foundRecovery = req.ModelRecovery
		}
		if req.Kind == core.PendingToolRecovery && req.ToolRecovery != nil && foundToolRecovery == nil {
			foundToolRecovery = req.ToolRecovery
		}
	}

	if m.activeQuestion != nil && m.activeQuestion.Submitting {
		// Keep selections visible until the submission command reports its result.
	} else if foundQuestion != nil {
		if m.activeQuestion == nil || m.questionKey(m.activeQuestion.Request) != m.questionKey(*foundQuestion) {
			m.activeQuestion = newActiveQuestion(*foundQuestion)
		}
	} else {
		m.activeQuestion = nil
	}

	if foundApproval != nil {
		if m.activeApproval == nil || m.activeApproval.Request.ID != foundApproval.ID {
			m.activeApproval = &ActiveApproval{Request: *foundApproval}
		}
	} else {
		m.activeApproval = nil
	}

	if foundRecovery != nil {
		if m.activeRecovery == nil || m.activeRecovery.CallID != foundRecovery.CallID || m.activeRecovery.Automatic != foundRecovery.Failure.Automatic {
			reason := string(foundRecovery.Failure.Category)
			if foundRecovery.Failure.StatusCode > 0 {
				reason = fmt.Sprintf("%s (status=%d, attempts=%d)", foundRecovery.Failure.Category, foundRecovery.Failure.StatusCode, foundRecovery.Failure.Attempts)
			}
			var reconnectAccount string
			switch foundRecovery.Failure.Code {
			case "model_login_required":
				reason = "The model account could not be used. Check your login."
				if m.modelConnections.Manager != nil {
					parts := strings.Split(m.currentModelProfile, ":")
					if len(parts) == 3 && parts[0] == "chatgpt" {
						reconnectAccount = parts[1]
					}
				}
			case "subscription_sharing_usage_limit_exceeded", "subscription_sharing_usage_unavailable":
				reason = "ChatGPT plan usage is unavailable. Manage your quota at https://chatgpt.com/settings/usage."
			}
			m.activeRecovery = &ActiveRecovery{
				Source: foundRecovery.Failure.Source, Uncertain: foundRecovery.Failure.Uncertain, Automatic: foundRecovery.Failure.Automatic, Mode: foundRecovery.Failure.Mode, Attempts: foundRecovery.Failure.Attempts, ServerUntil: foundRecovery.Failure.ServerUntil,
				ReconnectAccountID: reconnectAccount,
				RunID:              foundRecovery.RunID,
				ExecutionID:        foundRecovery.ExecutionID,
				InvocationID:       foundRecovery.InvocationID,
				CallID:             foundRecovery.CallID,
				Reason:             reason,
				RetryNotBefore:     foundRecovery.Failure.RetryNotBefore,
				Selected:           0,
			}
		}
	} else {
		m.activeRecovery = nil
	}

	if foundToolRecovery != nil {
		if m.activeToolRecovery == nil || m.activeToolRecovery.InvocationID != foundToolRecovery.InvocationID {
			errOutput := ""
			for i := len(m.entries) - 1; i >= 0; i-- {
				if m.entries[i].Kind == KindTool && (m.entries[i].ToolCallID == foundToolRecovery.CallID || m.entries[i].ToolName == foundToolRecovery.Tool) {
					errOutput = m.entries[i].ToolOutput
					break
				}
			}
			m.activeToolRecovery = &ActiveToolRecovery{
				InvocationID: foundToolRecovery.InvocationID,
				CallID:       foundToolRecovery.CallID,
				ToolName:     foundToolRecovery.Tool,
				Arguments:    string(foundToolRecovery.Arguments),
				ErrorOutput:  errOutput,
				RetryAllowed: foundToolRecovery.RetryAllowed,
				Selected:     0,
			}
		}
	} else {
		m.activeToolRecovery = nil
	}
}

func (m *tuiModel) showCommitted(v core.SessionView) {
	m.occupied = true
	m.loadTimeline(v.Session, v.Entries)
	m.input.composer.SetValue("")
	m.input.composer.Placeholder = "Read only · R retry · Ctrl+N new · Q quit"
	m.addSystemEntry("Session in use by another process. Showing committed history only.")
	m.updateLayout()
}
