package tui

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
)

func (m *tuiModel) resolveActiveQuestion() (tea.Model, tea.Cmd) {
	q := m.activeQuestion
	if q == nil || q.Submitting || len(q.Request.Questions) == 0 {
		return m, nil
	}

	q.currentDraft().Confirmed = true
	q.Error = ""
	m.recordQuestionAnswers(q)

	// Browse in request order, wrapping to skipped questions before submission.
	for offset := 1; offset < len(q.Request.Questions); offset++ {
		next := (q.CurrentIndex + offset) % len(q.Request.Questions)
		if !q.Drafts[next].Confirmed {
			q.CurrentIndex = next
			q.draftRevision++
			cmd := m.scheduleQuestionDraftSave(q)
			m.updateLayout()
			return m, cmd
		}
	}

	// Retain the answered batch until Core acknowledges the exact wait identity.
	cmd := m.submitQuestionBatch(q)
	m.refreshViewportContent()
	m.viewport.GotoBottom()
	m.updateLayout()
	return m, cmd
}

// Only a locally submitted planning turn can hand off automatically. The
// submission acknowledgement and terminal event can arrive in either order.
func (m *tuiModel) maybeAutoImplement(id string) tea.Cmd {
	if id == "" || id != m.run.autoPlanID || id == m.run.resumedExecution || m.run.restoringSession ||
		!m.orchestrator.Enabled || !m.orchestrator.AutoExecute || !m.planMode ||
		m.activePlanReview == nil || m.activePlanReview.ExecutionID != id || m.taskBusy() ||
		m.runtime == nil || m.activeCardKind() != cardPlanReview {
		return nil
	}
	m.run.autoPlanID = ""
	m.activePlanReview.Selected = 0
	_, cmd := m.resolveActivePlanReview()
	return cmd
}

func (m *tuiModel) resolveActivePlanReview() (tea.Model, tea.Cmd) {
	review := m.activePlanReview
	if review == nil {
		return m, nil
	}

	var mode plan.ImplementationMode
	switch review.Selected {
	case 0:
		mode = plan.ImplementSameContext
	case 1:
		mode = plan.ImplementNewContext
	default:
		return m.cancelActivePlanReview()
	}

	permissionMode := m.permissionMode
	m.activePlanReview = nil
	m.planMode = false
	if m.orchestrator.Enabled {
		m.refreshMainContextWindow()
	}
	m.run.submissionsInFlight++
	m.updateLayout()

	client := m.client
	sessionID, bindingGeneration := m.sessionID, m.bindingGeneration
	ctx := m.boundContext
	if ctx == nil {
		ctx = context.Background()
	}
	return m, func() tea.Msg {
		impl, err := plan.ImplementPlan(ctx, client, sessionID, review.ExecutionID, plan.ImplementationOptions{Mode: mode, PermissionMode: permissionMode})
		return planImplementedMsg{impl: impl, planText: review.Text, sessionID: sessionID, bindingGeneration: bindingGeneration, err: err}
	}
}

func (m *tuiModel) cancelActivePlanReview() (tea.Model, tea.Cmd) {
	if m.activePlanReview == nil {
		return m, nil
	}
	m.activePlanReview = nil
	m.addSystemEntry("Review closed · Continue discussing")
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) resolveActiveApproval() (tea.Model, tea.Cmd) {
	appr := m.activeApproval
	if appr == nil {
		return m, nil
	}
	var approvalDecision publictool.ApprovalDecision
	var decisionText string
	if appr.Request.RequireExplicitConfirmation {
		switch appr.Selected {
		case 0:
			approvalDecision = publictool.ApprovalAllowOnce
			decisionText = "Confirmed once"
		default:
			approvalDecision = publictool.ApprovalDeny
			decisionText = "Denied"
		}
	} else {
		switch appr.Selected {
		case 0:
			approvalDecision = publictool.ApprovalAllowOnce
			decisionText = "Allowed once"
		case 1:
			approvalDecision = publictool.ApprovalAllowSession
			decisionText = "Allowed for session"
		default:
			approvalDecision = publictool.ApprovalDeny
			decisionText = "Denied"
		}
	}
	apprID := appr.Request.ID
	toolName := appr.Request.Tool
	m.activeApproval = nil
	m.run.running = true
	m.run.thinking = false
	m.run.taskStartedAt = time.Now()
	m.scrolledUp = false
	m.refreshViewportContent()
	m.viewport.GotoBottom()
	m.updateLayout()

	m.addSystemEntry(fmt.Sprintf("%s tool execution for `%s`.", decisionText, toolName))

	runtime := m.runtime
	ctx := m.boundContext
	executionID := m.run.runningExecution
	sessionID, bindingGeneration := m.sessionID, m.bindingGeneration
	return m, tea.Batch(
		tickClock(),
		m.waitForExecution(executionID),
		func() tea.Msg {
			return approvalResolvedMsg{approvalID: apprID, sessionID: sessionID, bindingGeneration: bindingGeneration, err: runtime.ResolveApprovalDecision(ctx, apprID, approvalDecision)}
		},
	)
}

// approvalResolvedMsg reports the outcome of an approval decision sent to Core.
type approvalResolvedMsg struct {
	approvalID        string
	sessionID         string
	bindingGeneration uint64
	err               error
}

// finishApprovalResolution surfaces a failed decision instead of swallowing it:
// the card comes back and the run state stops claiming a task Core never resumed.
func (m *tuiModel) finishApprovalResolution(msg approvalResolvedMsg) tea.Cmd {
	if (msg.sessionID != "" && msg.sessionID != m.sessionID) || !m.matchesBinding(msg.bindingGeneration) {
		return nil
	}
	if msg.err == nil {
		return nil
	}
	m.run.running = false
	m.run.thinking = false
	m.addSystemEntry(fmt.Sprintf("Failed to resolve the tool approval %s: %v. Choose again below.", msg.approvalID, msg.err))
	m.checkPendingState(context.Background())
	m.updateLayout()
	return nil
}

// approveWithoutCard resolves an approval without a card when the active
// permission mode already grants every tool. It reports whether Core accepted the
// decision; a rejection must show the card, otherwise the task would stay paused
// with nothing on screen.
func (m *tuiModel) approveWithoutCard(request core.ApprovalRequest) bool {
	if request.RequireExplicitConfirmation {
		return false
	}
	if m.activePermission() != core.PermissionFullAccess || m.runtime == nil || request.ID == "" {
		return false
	}
	if _, failed := m.run.autoApprovalFailures[request.ID]; failed {
		return false
	}
	// Durable events omit the in-process permission snapshot. Read the
	// original wait before silently approving anything from a replay.
	if request.TurnPermission == "" {
		pending, err := m.runtime.PendingRequests(m.boundContext)
		if err != nil {
			return false
		}
		for _, item := range pending {
			if item.Approval != nil && item.Approval.ID == request.ID {
				request = *item.Approval
				break
			}
		}
	}
	if request.TurnPermission != core.PermissionFullAccess || request.RequireExplicitConfirmation {
		return false
	}
	if err := m.runtime.ResolveApprovalDecision(m.boundContext, request.ID, publictool.ApprovalAllowOnce); err != nil {
		slog.Warn("auto-approve tool call in full-access mode", "tool", request.Tool, "error", err)
		m.noteAutoApprovalFailure(request.ID)
		return false
	}
	return true
}

// noteAutoApprovalFailure reports a failed silent approval once and stops
// retrying that request so the card stays visible.
func (m *tuiModel) noteAutoApprovalFailure(approvalID string) {
	if m.run.autoApprovalFailures == nil {
		m.run.autoApprovalFailures = map[string]struct{}{}
	}
	m.run.autoApprovalFailures[approvalID] = struct{}{}
	m.addSystemEntry("Full-access auto-approval failed; resolve the tool approval below.")
}

func (m *tuiModel) resolveActiveToolRecovery(output string) (tea.Model, tea.Cmd) {
	tr := m.activeToolRecovery
	if tr == nil {
		return m, nil
	}
	retry := tr.RetryAllowed && tr.Selected == 0
	invocationID := tr.InvocationID
	toolName := tr.ToolName
	m.activeToolRecovery = nil
	m.run.running = true
	m.run.thinking = false
	m.run.taskStartedAt = time.Now()
	m.scrolledUp = false
	m.refreshViewportContent()
	m.viewport.GotoBottom()
	m.updateLayout()

	decisionStr := "Skipping"
	decision := core.ToolRecoverySkip
	if output != "" {
		decisionStr = "Recording supplied result for"
		decision = core.ToolRecoveryResolve
	} else if retry {
		decisionStr = "Retrying"
		decision = core.ToolRecoveryRetry
	}
	m.addSystemEntry(fmt.Sprintf("%s tool execution for `%s`.", decisionStr, toolName))

	runtime := m.runtime
	sessionID := m.sessionID
	bindingGeneration := m.bindingGeneration
	ctx := m.boundContext
	if ctx == nil {
		ctx = context.Background()
	}
	return m, func() tea.Msg {
		if err := runtime.ResolveToolRecovery(ctx, invocationID, core.ToolRecoveryResolution{Decision: decision, Output: output}); err != nil {
			return turnSubmittedMsg{sessionID: sessionID, bindingGeneration: bindingGeneration, err: err}
		}
		sub, err := runtime.Recover(ctx)
		return turnSubmittedMsg{sessionID: sessionID, bindingGeneration: bindingGeneration, submission: sub, err: err}
	}
}

// toggleReasoningExpansion toggles the expanded/collapsed state of the latest reasoning block.
func (m *tuiModel) toggleReasoningExpansion() (tea.Model, tea.Cmd) {
	if m.run.currentReasoningText != "" {
		m.run.reasoningLiveCollapsed = !m.run.reasoningLiveCollapsed
		m.refreshViewportContent()
		return m, nil
	}

	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].Kind == KindReasoning {
			m.entries[i].ReasoningExpanded = !m.entries[i].ReasoningExpanded
			if m.entries[i].ReasoningExpanded {
				m.entries[roundStartIndex(m.entries, i)].RoundExpanded = true
			}
			m.view.invalidateBlocks()
			m.refreshViewportContent()
			return m, nil
		}
	}
	m.addSystemEntry("No reasoning blocks")
	return m, nil
}

// roundStartIndex returns the first entry index of the tool round that contains idx.
func roundStartIndex(entries []TranscriptEntry, idx int) int {
	start := idx
	for start > 0 && isRoundMember(entries, start-1) {
		start--
	}
	return start
}

// roundEndIndex returns the exclusive end index of the tool round starting at idx.
func (m *tuiModel) roundEndIndex(idx int) int {
	end := idx + 1
	for end < len(m.entries) && isRoundMember(m.entries, end) {
		end++
	}
	return end
}

// roundLive reports whether the round spanning entries[start:end] is still running.
func (m *tuiModel) roundLive(start, end int) bool {
	for i := start; i < end; i++ {
		entry := m.entries[i]
		if entry.ToolRunning || entry.SubagentRunning || entry.ReasoningLive {
			return true
		}
	}
	if !m.run.running {
		return false
	}
	return m.activeExecutionRound(start) || (end == len(m.entries) && m.run.streamTextEmpty())
}

// roundExpanded reports whether a round renders expanded. The running round follows
// the user's explicit collapse so Ctrl+O and clicks work during execution, while a
// finished round follows its own flag.
func (m *tuiModel) roundExpanded(headIdx int, live bool) bool {
	if live || m.activeExecutionRound(headIdx) {
		return !m.roundsCollapsedByUser
	}
	return m.entries[headIdx].RoundExpanded
}

func (m *tuiModel) activeExecutionRound(headIdx int) bool {
	return m.run.running && m.run.runningExecution != "" && headIdx >= 0 && headIdx < len(m.entries) && m.entries[headIdx].ExecutionID == m.run.runningExecution
}

// toggleRoundExpansion flips one round between expanded and collapsed.
func (m *tuiModel) toggleRoundExpansion(headIdx int) {
	if m.activeExecutionRound(headIdx) || m.roundLive(headIdx, m.roundEndIndex(headIdx)) {
		m.roundsCollapsedByUser = !m.roundsCollapsedByUser
		return
	}
	m.entries[headIdx].RoundExpanded = !m.entries[headIdx].RoundExpanded
}

// beginRoundIfNeeded clears the running-round collapse override so a new round in
// the same turn opens expanded again.
func (m *tuiModel) beginRoundIfNeeded() {
	if m.run.running && m.roundsCollapsedByUser {
		return
	}
	if n := len(m.entries); n > 0 && isRoundMember(m.entries, n-1) {
		return
	}
	m.roundsCollapsedByUser = false
}

// toolRoundStarts returns the header entry index of every tool round in the transcript.
func (m *tuiModel) toolRoundStarts() []int {
	var starts []int
	for i := range m.entries {
		if !isRoundMember(m.entries, i) {
			continue
		}
		if i > 0 && isRoundMember(m.entries, i-1) {
			continue
		}
		starts = append(starts, i)
	}
	return starts
}

// toggleAllToolRounds expands every tool round when at least one is collapsed and
// collapses all of them otherwise. Sub-step expansion flags are left untouched.
func (m *tuiModel) toggleAllToolRounds() (tea.Model, tea.Cmd) {
	starts := m.toolRoundStarts()
	if len(starts) == 0 {
		return m, nil
	}
	expand := false
	for _, start := range starts {
		if !m.roundExpanded(start, m.roundLive(start, m.roundEndIndex(start))) {
			expand = true
			break
		}
	}
	for _, start := range starts {
		m.entries[start].RoundExpanded = expand
	}
	m.roundsCollapsedByUser = !expand
	m.view.invalidateBlocks()
	m.refreshViewportContent()
	return m, nil
}
