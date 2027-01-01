package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

const taskFailureWithoutDetails = "Task failed. Check the Lune TUI log in your user config directory."

type planImplementedMsg struct {
	pending           *pendingSubmission
	impl              plan.Implementation
	planText          string
	sessionID         string
	bindingGeneration uint64
	err               error
}

// planArchivedMsg reports the archived plan path produced by planArchiveCmd.
type planArchivedMsg struct {
	path string
	err  error
}

type clearCopyFeedbackMsg struct {
	at time.Time
}

// Update handles all incoming Bubble Tea messages and key events.
func (m *tuiModel) Update(msg tea.Msg) (updated tea.Model, cmd tea.Cmd) {
	if m.occupied {
		// No input, async action or prompt may turn a snapshot into a submission.
		switch event := msg.(type) {
		case tea.KeyPressMsg:
			switch event.String() {
			case "q", "esc", "ctrl+c":
				return m, tea.Quit
			case "ctrl+n":
				return m.startDraftSession()
			case "r", "enter":
				return m.switchToSession(m.sessionID)
			case "up", "k":
				m.viewport.ScrollUp(1)
			case "down", "j":
				m.viewport.ScrollDown(1)
			case "pgup":
				m.viewport.ScrollUp(max(1, m.viewport.Height()-1))
			case "pgdown":
				m.viewport.ScrollDown(max(1, m.viewport.Height()-1))
			case "home":
				m.viewport.GotoTop()
			case "end":
				m.viewport.GotoBottom()
			}
			m.afterScroll()
			return m, nil
		case tea.MouseWheelMsg, tea.WindowSizeMsg, tea.BackgroundColorMsg:
		default:
			return m, nil
		}
	}
	if handled, command := m.updateModelConnections(msg); handled {
		return m, command
	}
	wasRestoring := m.run.restoringSession
	wasCompacting := m.usage.compacting
	wasSelecting := m.input.selecting || m.input.composerSelecting || m.input.workingSelecting
	defer func() {
		if current, ok := updated.(*tuiModel); ok {
			if wasSelecting && !current.input.selecting && !current.input.composerSelecting && !current.input.workingSelecting && current.layoutReady {
				current.updateLayout()
			}
			if next := current.nextToolRevealFrame(); next != nil {
				cmd = tea.Batch(cmd, next)
			}
			if next := current.nextStreamRevealFrame(); next != nil {
				cmd = tea.Batch(cmd, next)
			}
			_, ticking := msg.(tickMsg)
			current.syncSpinner(ticking)
			if (wasRestoring && !current.run.restoringSession && current.run.processing) ||
				(!wasCompacting && current.usage.compacting && !current.run.processing) {
				cmd = tea.Batch(cmd, tickClock())
			}
			current.syncTerminalTitle()
			current.syncAttention()
			if !current.awayFromBottom() {
				current.unseenCompletion = ""
			}
		}
	}()

	var cmds []tea.Cmd
	switch event := msg.(type) {
	case sessionsLoadedMsg:
		return m.sessionsLoaded(event)
	case tea.MouseClickMsg:
		m.finishStreamReveal()
		if event.Y >= 0 && event.Y < m.viewport.Height() {
			m.finishToolRevealForInput(event.Y)
		} else {
			m.finishToolReveal()
		}
	case tea.MouseWheelMsg:
		m.finishStreamReveal()
		delta := 0
		switch event.Button {
		case tea.MouseWheelUp:
			delta = -1
		case tea.MouseWheelDown:
			delta = 1
		}
		picker := m.modals.model
		if m.modals.active() == modalNone && m.activeCardKind() == cardOrchestrator {
			picker = m.orchestratorPicker.picker
		}
		if picker != nil && delta != 0 {
			picker.scroll(delta, m.modelVisibleRows())
			m.updateLayout()
			return m, nil
		}
		if delta != 0 && m.handleOverlayMouseWheel(event, delta) {
			return m, nil
		}
		m.finishToolRevealForInput(0)
	case tea.KeyPressMsg:
		if key := event.String(); key == "pgup" || key == "pgdown" {
			m.finishToolRevealForInput(0)
		} else {
			m.finishToolReveal()
		}
	case tea.MouseMotionMsg:
		if m.input.selecting || m.input.composerSelecting || m.input.workingSelecting {
			m.finishStreamReveal()
			m.finishToolReveal()
		}
	case tea.PasteMsg:
		m.finishToolReveal()
	case tea.WindowSizeMsg, tea.BackgroundColorMsg:
		m.finishStreamReveal()
		m.finishToolReveal()
	}

	switch msg := msg.(type) {
	case streamRevealFrameMsg:
		m.advanceStreamReveal(msg)
		return m, nil
	case toolRevealFrameMsg:
		if msg.generation != m.view.toolRevealGeneration || !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		m.view.toolRevealPending = false
		if !m.canRevealTools() {
			m.finishToolReveal()
			return m, nil
		}
		if r := m.view.toolReveal; r != nil && r.advance(msg.at) {
			m.publishToolReveal(true)
		}
		return m, nil
	case goalActionMsg:
		return m.finishGoalAction(msg)
	case exportResultMsg:
		return m.handleExportResult(msg)
	case catalogRefreshedMsg:
		if !m.run.processing {
			m.refreshMainContextWindow()
		}
		if msg.err != nil {
			m.addSystemEntry("Some model lists could not refresh. Using cached models where available.")
		}
		m.checkAvailableModels()
		m.updateLayout()
		return m, nil
	case planArchivedMsg:
		return m.handlePlanArchived(msg)
	case fileMentionResultsMsg:
		return m.applyFileMentionResults(msg)
	case taskDiffMsg:
		return m.handleTaskDiff(msg)
	case diffLoadedMsg:
		return m.handleDiffLoaded(msg)
	case analysisAppliedMsg:
		if !m.matchesBinding(msg.generation) {
			return m, nil
		}
		m.run.submissionsInFlight = max(0, m.run.submissionsInFlight-1)
		if msg.err != nil {
			if !errors.Is(msg.err, context.Canceled) {
				msg.pending.acknowledged()
			}
			m.addSystemEntry("Report not applied: " + msg.err.Error())
			return m, nil
		}
		msg.pending.acknowledged()
		m.addSystemEntry("Report submitted to " + msg.submission.SessionID)
		return m.returnFromAnalysis()
	case analysisStartedMsg:
		return m.analysisStarted(msg)
	case tea.BackgroundColorMsg:
		UpdateTerminalBackground(msg.IsDark())
		m.applyThemeStyles()
		m.view.invalidateBlocks()
		m.refreshViewportContent()
		m.updateLayout()
		return m, nil

	case tea.ColorProfileMsg:
		commands := terminalColorProfileProbeCommands(msg.Profile, os.Getenv("TERM_PROGRAM"))
		if len(commands) == 0 {
			return m, nil
		}
		return m, tea.Batch(commands...)

	case tea.PasteMsg:
		if m.run.discardInFlight {
			return m, nil
		}
		if active := m.modals.active(); active != modalNone {
			cleaned := cleanToolInline(msg.Content)
			switch active {
			case modalRewind:
				if p := m.modals.rewind; p != nil && !p.confirm {
					p.search(p.query + cleaned)
					m.updateLayout()
				}
			case modalSessions:
				if !m.modals.sessions.confirmDelete {
					m.modals.sessions.filter += cleaned
					m.filterSessions()
					m.updateLayout()
				}
			case modalTitle:
				if m.modals.title != nil && cleaned != "" {
					m.modals.title.value += cleaned
					m.updateLayout()
				}
			case modalExport:
				if m.modals.export != nil && m.modals.export.editingPath && cleaned != "" {
					m.modals.export.customPath += cleaned
					m.updateLayout()
				}
			case modalModel:
				if p := m.modals.model; p != nil && p.withBudget && p.inModels && p.focus >= 1 && cleaned != "" {
					if !p.editingCustom {
						p.editingCustom = true
						p.customText = ""
					}
					p.customText = appendCappedText(p.customText, cleaned, 16)
					p.budgetErr = ""
					m.updateLayout()
				}
			case modalGoal:
				if p := m.modals.goal; p != nil && cleaned != "" {
					if p.editingBudgetRaw || p.editingBudget || (m.run.goal == nil && !m.planMode && p.focus == 1) {
						if !p.editingBudgetRaw {
							p.editingBudgetRaw = true
							p.budgetInput = ""
						}
						p.budgetInput = appendCappedText(p.budgetInput, cleaned, 16)
						p.notice = ""
						m.updateLayout()
					} else if p.acceptsTextInput() {
						p.objective += cleaned
						p.notice = ""
						m.updateLayout()
					}
				}
			case modalHelp:
				if m.modals.help != nil && cleaned != "" {
					m.filterHelpCommands(m.modals.help.query + cleaned)
					m.updateLayout()
				}
			}
			return m, nil
		}
		if m.activeCardKind() == cardEffort {
			return m, nil
		}
		if m.activeCardKind() == cardOrchestrator {
			if p := m.orchestratorPicker; p != nil && p.editing == orchestratorEditText {
				if cleaned := cleanToolInline(msg.Content); cleaned != "" {
					p.text = appendCappedText(p.text, cleaned, 16)
					p.err = ""
					m.updateLayout()
				}
			}
			return m, nil
		}
		if m.activeCardKind() == cardQuestion && m.activeQuestion.Submitting {
			return m, nil
		}
		if m.activeCardKind() == cardQuestion && len(m.activeQuestion.Request.Questions) > 0 && m.input.composer.Value() == "" {
			draft := m.activeQuestion.currentDraft()
			currIdx := min(m.activeQuestion.CurrentIndex, len(m.activeQuestion.Request.Questions)-1)
			currQ := m.activeQuestion.Request.Questions[currIdx]
			text := cleanToolInline(msg.Content)
			if draft.NotesOpen {
				if text != "" {
					draft.NoteText += text
					saveCmd := m.questionDraftChanged(m.activeQuestion)
					m.updateLayout()
					return m, saveCmd
				}
				m.updateLayout()
				return m, nil
			}
			if draft.Selected >= len(currQ.Options) {
				if text != "" {
					draft.Custom += text
					saveCmd := m.questionDraftChanged(m.activeQuestion)
					m.updateLayout()
					return m, saveCmd
				}
				m.updateLayout()
				return m, nil
			}
		}
		m.input.composer.InsertString(msg.Content)
		m.updateLayout()
		return m, nil

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.updateLayout()
		return m, nil

	case tickMsg:
		if m.showWorkingBand() || (m.activeRecovery != nil && !m.activeRecovery.RetryNotBefore.IsZero()) {
			m.view.invalidateLive()
			if m.layoutReady {
				m.updateLayout()
			}
			return m, tickClock()
		}

	case runtimeStreamReadyMsg:
		if msg.sessionID != "" && msg.sessionID != m.sessionID {
			return m, nil
		}
		if !m.matchesSubscription(msg.generation) {
			return m, nil
		}
		if msg.err != nil {
			if m.run.restoringSession {
				m.finishSessionRestore()
			}
			m.addSystemEntry("Failed to connect to runtime event stream: " + msg.err.Error())
			return m, m.reconnectRuntimeEventStream()
		}
		if msg.view != nil {
			if m.run.streamOffline {
				m.run.resetStream()
				m.resetStreamReveal()
				m.run.spinnerTools = nil
				m.applySessionView(*msg.view)
			} else {
				m.applyDraft(msg.view.Draft)
			}
			m.refreshViewportContent()
		}
		cmds := []tea.Cmd{nextRuntimeEvent(m.sessionID, msg.generation, msg.events)}
		if m.run.restoringSession {
			cmds = append(cmds, restoreWatchdogCmd(m.run.restoreGeneration))
		}
		return m, tea.Batch(cmds...)

	case runtimeReconnectMsg:
		if msg.sessionID != "" && msg.sessionID != m.sessionID {
			return m, nil
		}
		if msg.generation != 0 && !m.matchesSubscription(msg.generation) {
			return m, nil
		}
		return m, m.startRuntimeEventSubscription(true)

	case runtimeEventMsg:
		if msg.sessionID != "" && msg.sessionID != m.sessionID {
			return m, nil
		}
		if !m.matchesSubscription(msg.generation) {
			// A replaced subscription closed its channel; only the live one may
			// trigger a reconnect.
			return m, nil
		}
		if msg.event.Kind == "" && msg.events == nil {
			if m.run.restoringSession {
				m.finishSessionRestore()
			}
			return m, m.reconnectRuntimeEventStream()
		}
		var mod tea.Model
		var cmd tea.Cmd
		mod, cmd = m.processRuntimeEventNoRefresh(msg.event)
		m = mod.(*tuiModel)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		for _, batchEv := range msg.batch {
			mod, cmd = m.processRuntimeEventNoRefresh(batchEv)
			m = mod.(*tuiModel)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		if !m.run.restoringSession && (m.view.transcriptDirty || m.view.cachedDirty || m.view.liveDirty) {
			m.updateLayout()
		}
		if m.matchesSubscription(msg.generation) && msg.events != nil {
			cmds = append(cmds, nextRuntimeEvent(m.sessionID, msg.generation, msg.events))
		}
		return m, tea.Batch(cmds...)

	case runtimeRestoreSettledMsg:
		if m.run.restoringSession && msg.generation == m.run.restoreGeneration {
			m.finishSessionRestore()
		}
		return m, nil

	case restoreWatchdogMsg:
		if !m.run.restoringSession || msg.generation != m.run.restoreGeneration {
			return m, nil
		}
		// Only a restore that has gone completely quiet is settled here; an active
		// replay keeps its freeze until Core reports completion.
		if m.run.restoreStalled(time.Now(), restoreStallWindow) {
			m.finishSessionRestore()
			return m, nil
		}
		return m, restoreWatchdogCmd(msg.generation)

	case turnSubmittedMsg:
		if msg.err == nil {
			msg.pending.acknowledged()
		}
		if (msg.sessionID != "" && msg.sessionID != m.sessionID) || !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		if msg.countedSubmission {
			m.run.submissionsInFlight = max(0, m.run.submissionsInFlight-1)
		}
		if msg.err != nil {
			if msg.entryID != "" {
				for i := range m.entries {
					if m.entries[i].ID == msg.entryID && (m.entries[i].Kind == KindQueued || m.entries[i].Kind == KindUser) {
						if m.input.composer.Value() == "" && (msg.pending != nil || errors.Is(msg.err, core.ErrTaskPaused)) {
							draft := m.entries[i].Text
							if msg.pending != nil {
								draft = msg.pending.Text
							}
							msg.pending.acknowledged()
							m.input.composer.SetValue(draft)
						}
						m.entries = append(m.entries[:i], m.entries[i+1:]...)
						m.view.invalidateBlocks()
						break
					}
				}
			}
			if len(m.run.queuedTurns) == 0 && m.run.runningExecution == "" && m.run.submissionsInFlight == 0 {
				m.run.processing = false
			}
			if errors.Is(msg.err, core.ErrTaskPaused) {
				m.restoreRuntimeState(context.Background())
			}
			m.addSystemEntry("Failed to submit task: " + msg.err.Error())
			m.updateLayout()
			return m, nil
		}
		if msg.entryID != "" {
			for i := range m.entries {
				if m.entries[i].ID == msg.entryID {
					m.entries[i].ExecutionID = msg.submission.ExecutionID
					break
				}
			}
		}
		if msg.steerRequested && msg.submission.Mode == core.QueueInput {
			m.addSystemEntry(fmt.Sprintf("Queued separately with %s permissions. The running task will not receive this message.", msg.submission.PermissionMode))
		}
		if msg.autoPlan && msg.submission.ParentExecutionID == "" {
			m.run.autoPlanID = msg.submission.ExecutionID
		}
		if status := m.run.terminalTurns[msg.submission.ExecutionID]; terminalTurn(status) {
			m.settleTerminalTurn(msg.submission.ExecutionID, status)
			m.updateLayout()
			if msg.autoPlan && status == core.TaskCompleted {
				return m, m.maybeAutoImplement(msg.submission.ExecutionID)
			}
			return m, nil
		}
		m.pausedCheckpoint = nil
		if msg.submission.Status == core.SubmissionQueued {
			alreadyPromoted := m.run.processing && m.run.runningExecution == msg.submission.ExecutionID
			if msg.entryID != "" {
				for i := range m.entries {
					if m.entries[i].ID == msg.entryID && m.entries[i].Kind == KindUser && m.entries[i].ToolCallID == msg.submission.ExecutionID {
						alreadyPromoted = true
						break
					}
				}
			}
			queued := m.queuedItem(msg.submission.ExecutionID)
			if queued == nil && !alreadyPromoted {
				m.run.queuedTurns = append(m.run.queuedTurns, QueuedItem{
					ExecutionID: msg.submission.ExecutionID,
				})
				queued = &m.run.queuedTurns[len(m.run.queuedTurns)-1]
			}
			if queued != nil {
				queued.QueueID = msg.submission.QueueID
				queued.ParentExecutionID = msg.submission.ParentExecutionID
			}
			for i := len(m.entries) - 1; i >= 0; i-- {
				if m.entries[i].ID == msg.entryID || msg.entryID == "" && m.entries[i].Kind == KindQueued && m.entries[i].ToolCallID == "" {
					m.entries[i].ToolCallID = msg.submission.ExecutionID
					break
				}
			}
			if injected, ok := m.run.pendingInjected[msg.submission.ExecutionID]; ok {
				delete(m.run.pendingInjected, msg.submission.ExecutionID)
				m.promoteInjectedInput(injected)
			}
			m.refreshViewportContent()
			return m, nil
		}
		m.run.processing = true
		m.run.runningExecution = msg.submission.ExecutionID
		m.roundsCollapsedByUser = false
		m.updateLayout()
		m.refreshViewportContent()
		cmds = append(cmds, tickClock(), m.waitForExecution(msg.submission.ExecutionID))
		return m, tea.Batch(cmds...)

	case turnFinishedMsg:
		if (msg.sessionID != "" && msg.sessionID != m.sessionID) || !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		return m, m.finishTurn(msg)

	case questionSubmittedMsg:
		if !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		return m, m.finishQuestionSubmission(msg)

	case questionDraftSaveDueMsg:
		return m, m.handleQuestionDraftSaveDue(msg)

	case questionDraftSavedMsg:
		return m, m.finishQuestionDraftSave(msg)

	case approvalResolvedMsg:
		return m, m.finishApprovalResolution(msg)

	case compactDoneMsg:
		if (msg.sessionID != "" && msg.sessionID != m.sessionID) || !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		started := m.usage.compactionStartedAt
		if !m.run.compactInFlight {
			started = time.Time{}
		}
		m.run.compactInFlight = false
		m.view.invalidateLive()
		m.run.compactionQuitRequested = false
		m.usage.resetCompaction()
		switch {
		case msg.err != nil:
			m.finishSystemEntry(msg.entryID, "Compact failed: "+model.CompactionFailureReason(msg.err)+".")
		case msg.result.Compacted:
			m.usage.applyCompactResult(msg.result.After)
			m.restoreCompactedMetrics(msg.result.After)
			m.finishSystemEntry(msg.entryID, formatManualCompactionResult(msg.result, started))
		default:
			m.finishSystemEntry(msg.entryID, "Nothing to compact")
		}
		m.updateLayout()
		return m, nil

	case mcpAuthDoneMsg:
		if msg.generation != m.modals.mcp.authGeneration {
			return m, nil
		}
		if m.modals.mcp.authCancel != nil {
			m.modals.mcp.authCancel()
			m.modals.mcp.authCancel = nil
		}
		m.modals.mcp.authName = ""
		if msg.err != nil {
			m.addSystemEntry(fmt.Sprintf("Failed to authenticate MCP server `%s`: %v", msg.name, msg.err))
		} else {
			m.addSystemEntry(fmt.Sprintf("MCP · `%s` authorized", msg.name))
		}
		m.updateLayout()
		return m, nil

	case sessionForkedMsg:
		if (msg.sessionID != "" && msg.sessionID != m.sessionID) ||
			!m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		if msg.err != nil {
			m.addSystemEntry("Fork failed: " + msg.err.Error())
			return m, nil
		}
		if err := m.bindSessionRuntime(context.Background(), msg.session.ID); err != nil {
			m.addSystemEntry("Failed to bind forked session runtime: " + err.Error())
			return m, nil
		}
		m.addSystemEntry("Forked · " + msg.session.ID)
		return m, m.subscribeRuntimeEvents()

	case planImplementedMsg:
		if (msg.sessionID != "" && msg.sessionID != m.sessionID) ||
			!m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		m.run.submissionsInFlight = max(0, m.run.submissionsInFlight-1)
		if msg.err != nil {

			m.planMode = true
			if m.orchestrator.Enabled {
				m.refreshMainContextWindow()
			}
			m.addSystemEntry("Plan implementation failed: " + msg.err.Error())
			return m, nil
		}
		var planCmds []tea.Cmd
		if msg.impl.SessionID != "" && msg.impl.SessionID != m.sessionID {
			if err := m.bindSessionRuntime(context.Background(), msg.impl.SessionID); err != nil {

				m.addSystemEntry("Failed to bind new plan session: " + err.Error())
				return m, nil
			}
			planCmds = append(planCmds, m.subscribeRuntimeEvents())
		}
		msg.pending.acknowledged()
		message := "Starting plan implementation."
		m.addSystemEntry(message)
		if archive := planArchiveCmd(m.workspaceStateDir(), msg.planText); archive != nil {
			planCmds = append(planCmds, archive)
		}
		m.run.processing = true
		m.run.taskStartedAt = time.Now()
		m.run.runningExecution = msg.impl.Submission.ExecutionID
		m.updateLayout()
		planCmds = append(planCmds, tickClock(), m.waitForExecution(msg.impl.Submission.ExecutionID))
		return m, tea.Batch(planCmds...)

	case taskDiscardedMsg:
		if !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		m.run.discardInFlight = false
		if msg.err != nil {
			m.finishSystemEntry(msg.entryID, "Discard failed: "+msg.err.Error())
			m.updateLayout()
			return m, nil
		}
		if m.activeQuestion != nil {
			delete(m.run.questionSubmissions, m.questionKey(m.activeQuestion.Request))
		}
		m.pausedCheckpoint = nil
		m.activeRecovery = nil
		m.activeToolRecovery = nil
		m.activeQuestion = nil
		m.run.processing = false
		m.run.compactInFlight = false
		m.run.compactionQuitRequested = false
		m.usage.resetCompaction()
		if !msg.discarded {
			m.finishSystemEntry(msg.entryID, "No paused task")
		} else if msg.source == discardSourceModelRecovery {
			m.finishSystemEntry(msg.entryID, "Model recovery discarded")
		} else {
			m.finishSystemEntry(msg.entryID, "Paused task discarded")
		}
		m.updateLayout()
		return m, nil

	case queuedTurnCancelledMsg:
		if !m.matchesBinding(msg.bindingGeneration) {
			return m, nil
		}
		m.settleQueuedTurnCancellation(msg)
		return m, nil

	case clearCopyFeedbackMsg:
		if msg.at.Equal(m.input.copyFeedbackExpiresAt) && !time.Now().Before(msg.at) {
			m.input.copyFeedback = ""
			m.input.copyFeedbackError = false
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)

	case tea.MouseWheelMsg:
		var vpCmd tea.Cmd
		m.viewport, vpCmd = m.viewport.Update(msg)
		m.afterScroll()
		if m.input.selecting {
			totalLines := m.viewport.TotalLineCount()
			m.input.selectEndDocRow = clamp(m.viewport.YOffset()+m.input.selectEndY, 0, max(0, totalLines-1))
			if m.viewport.AtBottom() && msg.Button == tea.MouseWheelDown && totalLines > 0 {
				m.input.selectEndDocRow = totalLines - 1
				m.input.selectEndX = m.viewport.Width()
			}
		}
		if m.layoutReady {
			m.updateLayout()
		}
		return m, vpCmd

	case tea.MouseClickMsg:
		if m.modals.shortcuts {
			m.modals.shortcuts = false
			m.updateLayout()
			return m, nil
		}
		if msg.Button == tea.MouseLeft {
			if handled, cmd := m.handleOverlayMouseClick(msg); handled {
				return m, cmd
			}
		}
		if msg.Button == tea.MouseLeft && m.isComposerMousePoint(msg.X, msg.Y) {
			m.clearTranscriptSelection()
			m.input.composerSelecting = true
			m.input.composer.Focus()
			x, y := m.composerMousePosition(msg.X, msg.Y)
			m.input.composer.BeginSelection(x, y)
			return m, nil
		}
		m.input.composerSelecting = false
		m.input.composer.ClearSelection()
		vpEnd := m.viewport.Height()
		if msg.Button == tea.MouseLeft {
			if msg.Y >= 0 && msg.Y < vpEnd {
				m.input.clearWorkingSelection()
				m.restoreTranscriptWindow()
				m.input.selecting = true
				m.input.selectStartX = msg.X
				m.input.selectStartY = msg.Y
				m.input.selectEndX = msg.X
				m.input.selectEndY = msg.Y
				m.input.selectStartDocRow = m.viewport.YOffset() + msg.Y
				m.input.selectEndDocRow = m.input.selectStartDocRow
				m.input.selectedText = ""
				return m, nil
			}
			if workingRow := m.workingStatusRow(max(20, m.width-4)); workingRow >= 0 && msg.Y == workingRow {
				m.clearTranscriptSelection()
				m.input.workingSelecting = true
				m.input.workingSelectStartX = msg.X
				m.input.workingSelectEndX = msg.X
				return m, nil
			}
			if m.awayFromBottom() {
				m.restoreTranscriptWindow()
				m.followBottom()
				m.clearTranscriptSelection()
				return m, nil
			}
			m.clearTranscriptSelection()
		}

	case tea.MouseMotionMsg:
		if m.input.draggingSlider != nil {
			m.applySliderAtRatio(m.input.draggingSlider.id, m.input.draggingSlider.ratio(msg.X))
			return m, nil
		}
		if m.input.composerSelecting {
			x, y := m.composerMousePosition(msg.X, msg.Y)
			m.input.composer.ExtendSelection(x, y)
			return m, nil
		}
		if m.input.workingSelecting {
			m.input.workingSelectEndX = msg.X
			return m, nil
		}
		if m.input.selecting {
			m.restoreTranscriptWindow()
			vpEnd := m.viewport.Height()
			m.input.selectEndX = msg.X
			m.input.selectEndY = msg.Y
			if msg.Y >= vpEnd {
				m.viewport.ScrollDown(2)
				m.afterScroll()
			} else if msg.Y < 0 {
				m.viewport.ScrollUp(2)
				m.afterScroll()
			}
			m.view.invalidateLive()
			if m.layoutReady {
				m.updateLayout()
			}
			totalLines := m.viewport.TotalLineCount()
			m.input.selectEndDocRow = clamp(m.viewport.YOffset()+m.input.selectEndY, 0, max(0, totalLines-1))
			return m, nil
		}

	case tea.MouseReleaseMsg:
		if m.input.draggingSlider != nil {
			m.input.draggingSlider = nil
			return m, nil
		}
		if m.input.composerSelecting {
			m.input.composerSelecting = false
			m.input.composer.EndSelection()
			return m, nil
		}
		if m.input.workingSelecting {
			m.input.workingSelectEndX = msg.X
			m.input.workingSelecting = false
			line := m.currentWorkingLine(max(20, m.width-4))
			lineWidth := ansi.StringWidth(line)
			c1 := max(0, min(min(m.input.workingSelectStartX, m.input.workingSelectEndX), lineWidth))
			c2 := max(0, min(max(m.input.workingSelectStartX, m.input.workingSelectEndX), lineWidth))
			if c1 < c2 {
				if text := strings.TrimRight(ansi.Strip(ansi.Cut(line, c1, c2)), " "); strings.TrimSpace(text) != "" {
					m.input.selectedText = text
					return m, m.copyTextToClipboard(text)
				}
			}
			m.input.clearWorkingSelection()
			return m, nil
		}
		if m.input.selecting {
			totalLines := m.viewport.TotalLineCount()
			m.input.selectEndX = msg.X
			m.input.selectEndY = msg.Y
			m.input.selectEndDocRow = clamp(m.viewport.YOffset()+msg.Y, 0, max(0, totalLines-1))
			text := m.extractSelectedText()
			m.input.selecting = false
			if strings.TrimSpace(text) != "" {
				m.input.selectedText = text
				return m, m.copyTextToClipboard(text)
			}
			if msg.X == m.input.selectStartX && m.input.selectStartDocRow == m.input.selectEndDocRow {
				vpRow := msg.Y
				absLine := m.viewport.YOffset() + vpRow
				toggled := false
				for _, rng := range m.view.entryLineRanges {
					if absLine >= rng.StartLine && absLine <= rng.EndLine && rng.EntryIndex >= 0 && rng.EntryIndex < len(m.entries) {
						if rng.IsRoundHeader || rng.IsRoundFooter {
							m.toggleRoundExpansion(rng.EntryIndex)
							toggled = true
							break
						}
						switch m.entries[rng.EntryIndex].Kind {
						case KindTool:
							m.entries[rng.EntryIndex].ToolExpanded = !m.entries[rng.EntryIndex].ToolExpanded
							toggled = true
						case KindReasoning:
							m.entries[rng.EntryIndex].ReasoningExpanded = !m.entries[rng.EntryIndex].ReasoningExpanded
							toggled = true
						case KindSubagent:
							m.entries[rng.EntryIndex].SubagentExpanded = !m.entries[rng.EntryIndex].SubagentExpanded
							toggled = true
						}
						break
					}
				}
				if !toggled {
					lines := strings.Split(m.viewport.View(), "\n")
					if vpRow >= 0 && vpRow < len(lines) {
						lineText := lines[vpRow]
						if strings.Contains(lineText, "Ran") || strings.Contains(lineText, "Explored") || strings.Contains(lineText, "Failed") || strings.Contains(lineText, "Running") || strings.Contains(lineText, "expand") || strings.Contains(lineText, "collapse") || strings.Contains(lineText, "Show less") {
							for i := len(m.entries) - 1; i >= 0; i-- {
								if isRoundMember(m.entries, i) {
									m.toggleRoundExpansion(roundStartIndex(m.entries, i))
									toggled = true
									break
								}
							}
						}
					}
				}
				if toggled {
					m.view.invalidateBlocks()
					m.refreshViewportContent()
				}
			}
			m.clearTranscriptSelection()
			return m, nil
		}
	}

	// Default composer update
	var compCmd tea.Cmd
	m.input.composer, compCmd = m.input.composer.Update(msg)
	if compCmd != nil {
		cmds = append(cmds, compCmd)
	}

	return m, tea.Batch(cmds...)
}

func (m *tuiModel) finishTurn(msg turnFinishedMsg) tea.Cmd {
	executionID := msg.executionID
	if executionID == "" {
		executionID = msg.result.ExecutionID
	}
	if executionID == "" {
		executionID = m.run.runningExecution
	}
	if executionID == "" {
		return nil
	}
	if msg.generation != 0 && m.run.awaitingTurns[executionID] != msg.generation {
		return nil
	}
	if msg.result.Status == core.TaskPaused && m.stalePause(executionID, "") {
		delete(m.run.awaitingTurns, executionID)
		if m.hasTerminalReceipt(executionID) {
			return m.awaitExecutionResult(executionID)
		}
		return m.waitForExecution(executionID)
	}
	_, awaiting := m.run.awaitingTurns[executionID]
	m.settleTerminalTurn(executionID, msg.result.Status)
	active := m.run.runningExecution == executionID || m.run.runningExecution == "" && awaiting
	if !active && !awaiting {
		return nil
	}
	if msg.result.Status == core.TaskCancelled {
		msg.err = nil
	}
	delete(m.run.awaitingTurns, executionID)

	delete(m.run.interruptedExecutions, executionID)
	if m.run.taskSnapshot.ExecutionID == executionID {
		m.run.taskSnapshot.Status = msg.result.Status
	}

	var planText string
	if msg.result.Status == core.TaskCompleted {
		if extracted := plan.Extract(msg.result.Response); extracted != nil {
			planText = extracted.Text
		}
	}
	queuedFollowup := len(m.run.queuedTurns) > 0
	if m.runtime != nil {
		if state, err := m.runtime.State(context.Background()); err == nil {
			m.reconcileQueue(state, executionID)
			queuedFollowup = len(m.run.queuedTurns) > 0 ||
				state.Task.Status == core.TaskRunning && state.Task.ExecutionID != executionID
		} else {
			queuedFollowup = true
			if planText != "" && executionID != m.run.resumedExecution {
				m.addSystemEntry("Could not confirm the session queue; the plan is still in the conversation.")
			}
		}
	}
	m.finalizeTurnOutput(planText, msg.result.Response, executionID, !queuedFollowup && executionID != m.run.resumedExecution)
	if msg.err != nil {
		m.recordTaskFailure(executionID, msg.err.Error())
	} else if msg.result.Status == core.TaskFailed {
		if msg.result.ModelFailure != nil {
			reason := string(msg.result.ModelFailure.Category)
			if reason == "" {
				reason = "model request failed"
			}
			var details []string
			if msg.result.ModelFailure.StatusCode > 0 {
				details = append(details, fmt.Sprintf("HTTP %d", msg.result.ModelFailure.StatusCode))
			}
			if msg.result.ModelFailure.Code != "" {
				details = append(details, msg.result.ModelFailure.Code)
			}
			if msg.result.ModelFailure.Parameter != "" {
				details = append(details, "field "+msg.result.ModelFailure.Parameter)
			}
			if len(details) > 0 {
				reason += " (" + strings.Join(details, ", ") + ")"
			}
			m.recordTaskFailure(executionID, reason)
		} else if msg.result.BudgetReason != "" {
			m.addSystemEntry(fmt.Sprintf("Task stopped: execution budget limit reached (`%s`).", msg.result.BudgetReason))
		} else {
			m.recordTaskFailure(executionID, "")
		}
	}
	if active {
		m.run.processing = false
		m.run.thinking = false
		m.run.taskActivity = ""
		if msg.result.Status == core.TaskPaused {
			if m.pausedCheckpoint == nil {
				m.pausedCheckpoint = m.pausedCheckpointFor(executionID)
			}
			m.checkPendingState(context.Background())
		} else {
			m.run.runningExecution = ""
			m.pausedCheckpoint = nil
			m.activeRecovery = nil
			m.activeToolRecovery = nil
		}
	}
	m.refreshViewportContent()
	m.updateLayout()
	if active && msg.err == nil && msg.result.Status == core.TaskCompleted && !queuedFollowup && planText != "" {
		return m.maybeAutoImplement(executionID)
	}
	return nil
}

func (m *tuiModel) taskFailureEntry(executionID string) int {
	for i := len(m.entries) - 1; i >= 0; i-- {
		entry := m.entries[i]
		if entry.Kind == KindSystem && entry.ExecutionID == executionID &&
			(entry.Text == taskFailureWithoutDetails || strings.HasPrefix(entry.Text, "Task failed: ")) {
			return i
		}
	}
	return -1
}

func (m *tuiModel) recordTaskFailure(executionID, reason string) {
	reason = strings.TrimSpace(terminaltext.Sanitize(reason))
	if i := m.taskFailureEntry(executionID); i >= 0 {
		if reason != "" && m.entries[i].Text == taskFailureWithoutDetails {
			m.entries[i].Text = "Task failed: " + reason
			m.view.invalidateEntry(i)
		}
		return
	}
	text := taskFailureWithoutDetails
	if reason != "" {
		text = "Task failed: " + reason
	}
	m.addSystemEntry(text)
	m.entries[len(m.entries)-1].ExecutionID = executionID
}

func (m *tuiModel) finishTurnEvent(event core.Event) {
	executionID := event.ExecutionID
	if event.Status == core.TaskFailed && executionID != "" && event.Err != "" && !m.staleTaskAttempt(executionID, event.TaskID) {
		if executionID == m.run.runningExecution || m.taskFailureEntry(executionID) >= 0 {
			m.recordTaskFailure(executionID, event.Err)
		}
	}
	if event.Status == core.TaskPaused && m.run.wasInterrupted(executionID) {
		return
	}
	if executionID == "" || executionID != m.run.runningExecution {
		return
	}
	if m.staleTaskAttempt(executionID, event.TaskID) ||
		(event.Status == core.TaskPaused && m.stalePause(executionID, event.TaskID)) {
		return
	}
	if event.Status == core.TaskPaused && !m.run.processing {
		if _, awaiting := m.run.awaitingTurns[executionID]; !awaiting {
			return
		}
	}
	if m.run.taskSnapshot.ExecutionID == executionID && m.run.taskSnapshot.Status == event.Status {
		return
	}
	main := m.ensureAgentMetrics("lead")
	switch event.Status {
	case core.TaskPaused:
		main.Status, main.Activity = "Paused", "Paused for input or recovery"
	case core.TaskFailed:
		main.Status, main.Activity = "Failed", "Failed"
	case core.TaskCancelled:
		main.Status, main.Activity = "Cancelled", "Cancelled"
	default:
		main.Status, main.Activity = "Completed", "Completed"
	}
	if !main.StartedAt.IsZero() {
		main.Duration = time.Since(main.StartedAt)
	}
	if main.Duration <= 0 && !m.run.taskStartedAt.IsZero() {
		main.Duration = time.Since(m.run.taskStartedAt)
	}
	m.noteTurnFinished(executionID, event.Status, main.Duration)
	m.run.taskSnapshot.ExecutionID = executionID
	m.run.taskSnapshot.Status = event.Status
	m.run.thinking = false
	m.run.taskActivity = ""
	m.usage.resetCompaction()
	// Keep the live transcript until WaitTurn supplies the authoritative response
	// and ProposedPlan; finalizing here would briefly erase a completed plan.
	if event.Status == core.TaskPaused {
		if m.pausedCheckpoint == nil {
			m.pausedCheckpoint = m.pausedCheckpointFor(executionID)
		}
		m.checkPendingState(context.Background())
	} else {
		m.pausedCheckpoint = nil
		m.activeRecovery = nil
		m.activeToolRecovery = nil
	}
	m.view.invalidateLive()
	m.updateLayout()
}

func (m *tuiModel) pausedCheckpointFor(executionID string) *PausedCheckpoint {
	checkpoint := &PausedCheckpoint{ExecutionID: executionID}
	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].Kind == KindUser {
			break
		}
		if m.entries[i].Kind == KindTool {
			checkpoint.ToolCount++
			if checkpoint.LastToolName == "" {
				checkpoint.LastToolName = m.entries[i].ToolName
			}
		}
	}
	return checkpoint
}
