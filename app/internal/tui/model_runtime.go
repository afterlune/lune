package tui

import (
	"context"
	"encoding/json"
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
	if err := settings.ApplyTerminalDefaults(ctx, m.client, sessionID); err != nil {
		return fmt.Errorf("set default reasoning effort: %w", err)
	}
	if err := m.flushQuestionDraft(ctx); err != nil {
		return fmt.Errorf("save question draft before switching sessions: %w", err)
	}
	rt, err := m.client.OpenSessionRuntime(ctx, sessionID)
	if err != nil {
		return err
	}
	keepRuntime := false
	defer func() {
		if !keepRuntime {
			_ = rt.Close(context.Background())
		}
	}()
	cursor, err := resumeEventCursor(ctx, rt)
	if err != nil {
		return fmt.Errorf("read session event cursor: %w", err)
	}
	saved, err := m.client.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	state, err := rt.State(ctx)
	if err != nil {
		return err
	}
	pending, err := rt.PendingRequests(ctx)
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
	m.run.lastEventCursor = cursor
	m.run.resumedExecution = state.Task.ExecutionID
	m.runtime = rt
	keepRuntime = true
	m.sessionID = sessionID
	m.currentModel = m.client.ModelForSession(ctx, sessionID)
	m.loadSessionSnapshot(saved)
	m.restoreRuntimeSnapshot(state)
	m.applyPendingRequests(pending)
	m.updateLayout()
	return nil
}

// Capture the cursor before reading the snapshot so a concurrent completion
// is either represented by the snapshot or still delivered by the stream.
func resumeEventCursor(ctx context.Context, runtime *core.SessionRuntime) (int64, error) {
	events, err := runtime.RecentRuntimeEvents(ctx, 1)
	if err != nil || len(events) == 0 {
		return 0, err
	}
	return events[0].Cursor, nil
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
		ctx := context.Background()
		if state, err := m.runtime.State(ctx); err == nil && !m.run.running && !m.hasPausedTask() {
			// Adopt Core's state when the model is idle; an in-flight local turn or a
			// paused checkpoint stays authoritative.
			m.restoreRuntimeSnapshot(state)
		}
		m.checkPendingState(ctx)
	}
	m.refreshSessionUsageSnapshot(context.Background())
	m.selectMainSpeed()
	m.refreshViewportContent()
	m.updateLayout()
}

func (m *tuiModel) refreshSessionUsageSnapshot(ctx context.Context) {
	if m.client == nil || m.sessionID == "" {
		return
	}
	saved, err := m.client.GetSession(ctx, m.sessionID)
	if err != nil {
		return
	}
	m.usage.applyTotals(saved.SessionUsage)
	for _, record := range saved.UsageRequests {
		m.run.countUsage(record.ExecutionID, record.AgentID, record.RequestID, record.RequestAttempt)
	}
	m.usage.clearLastRequest()

	if len(saved.AgentUsage) > 0 {
		for agentID, totals := range saved.AgentUsage {
			stats := m.ensureAgentMetrics(agentID)
			stats.loadSpeeds(totals)
			stats.InputTokens = totals.Input
			stats.OutputTokens = totals.Output
			stats.CachedTokens = totals.Cached
			stats.ReasoningTokens = totals.Reasoning
		}
	} else if m.usage.seededSessionUsage {
		stats := m.ensureAgentMetrics("lead")
		stats.InputTokens = saved.SessionUsage.Input
		stats.OutputTokens = saved.SessionUsage.Output
		stats.CachedTokens = saved.SessionUsage.Cached
		stats.ReasoningTokens = saved.SessionUsage.Reasoning
	}

	last, hasLast := latestLeadUsageRecord(saved.UsageRequests)
	if hasLast {
		window := int64(0)
		switch {
		case m.run.running && m.run.taskSnapshot.ContextWindow > 0:
			window = m.run.taskSnapshot.ContextWindow
		case saved.Settings.ContextWindow != nil && *saved.Settings.ContextWindow > 0:
			window = *saved.Settings.ContextWindow
		default:
			window = last.ContextWindow
		}
		m.usage.applyLeadRequest(last.Usage.InputTokens, last.Usage.InputTokensDetails.CachedTokens,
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

	// bindSessionRuntime resets per-session state, so capture the deferred choices first.
	title := m.pendingTitle
	profile := m.pendingModelProfile
	effort := m.reasoningEffort
	fast := m.fastMode
	permission, planPermission := m.permissionMode, m.planPermission

	created, err := m.client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		return err
	}
	// Write the deferred choices before anything binds the session. A failure here
	// deletes the session and keeps the pending values, so the next attempt still
	// applies them; binding first would silently drop them on later attempts.
	if err := m.applyDraftSettings(ctx, created.ID, title, profile, effort, fast); err != nil {
		_ = m.client.DeleteSession(ctx, created.ID)
		return err
	}
	if err := m.bindSessionRuntime(ctx, created.ID); err != nil {
		_ = m.client.DeleteSession(ctx, created.ID)
		return err
	}
	m.permissionMode, m.planPermission = permission, planPermission
	m.pendingTitle = ""
	m.pendingModelProfile = ""
	m.saveLastSessionDefaults()
	m.refreshViewportContent()
	return nil
}

// applyDraftSettings stores the /title, model and effort choices made while the
// session was still a draft. It runs before the session is bound, so a rejected
// value cannot leave a half-applied session behind.
func (m *tuiModel) applyDraftSettings(ctx context.Context, sessionID, title, profile, effort string, fast bool) error {
	if title != "" {
		if err := m.client.SetSessionTitle(ctx, sessionID, title); err != nil {
			return fmt.Errorf("apply session title: %w", err)
		}
	}
	if profile != "" {
		if err := applySessionModelProfile(ctx, m.client, sessionID, profile); err != nil {
			return fmt.Errorf("apply session model profile: %w", err)
		}
	}
	if effort != "" || fast || m.orchestrator.Planning.Profile != "" || m.pendingPermission != "" || m.pendingPlanPermission != "" {
		if err := m.applySessionSettings(ctx, sessionID, func(settings *core.SessionSettings) {
			if m.pendingPlanPermission != "" {
				var err error
				settings.Extensions, err = workflowplan.SetPreferredPermissionMode(settings.Extensions, m.pendingPlanPermission)
				if err != nil {
					return
				}
			}
			if m.pendingPermission != "" {
				settings.PermissionMode = string(m.pendingPermission)
			}
			_ = subagent.SetOrchestratorOnSession(settings, m.orchestrator)
			settings.ReasoningEffort = effort
			settings.FastMode = fast
		}); err != nil {
			return fmt.Errorf("apply session model settings: %w", err)
		}
	}
	return nil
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

// hasPausedTask reports whether the current session has an interrupted checkpoint or pending recovery.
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
				if mgr := m.askUserManager(); mgr != nil && m.client != nil {
					if raw, found, err := mgr.GetDraft(context.Background(), m.sessionID, askuser.WaitKey{
						ExecutionID: parsed.ExecutionID, RunID: parsed.RunID, InvocationID: parsed.InvocationID, CallID: parsed.CallID,
					}); err == nil && found && len(raw) > 0 {
						parsed.DraftPayload = append(json.RawMessage(nil), raw...)
						var d askuser.Draft
						if json.Unmarshal(raw, &d) == nil {
							parsed.Draft = &d
						}
					}
				}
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
		if !m.approveWithoutCard(*foundApproval) {
			if m.activeApproval == nil || m.activeApproval.Request.ID != foundApproval.ID {
				m.activeApproval = &ActiveApproval{
					Request:  *foundApproval,
					Selected: 0,
				}
			}
		}
	} else {
		m.activeApproval = nil
	}

	if foundRecovery != nil {
		if m.activeRecovery == nil || m.activeRecovery.CallID != foundRecovery.CallID {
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
