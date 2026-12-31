package tui

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/slashcmd"
)

// builtinCommands is the TUI view of the shared slash command registry.
// Order here is the completion order users see while typing.
var builtinCommands = slashcmd.For(slashcmd.TargetTUI)

func filterCommands(prefix string) []AutocompleteItem {
	prefix = strings.ToLower(prefix)
	var matches []AutocompleteItem
	for _, item := range builtinCommands {
		if strings.HasPrefix(strings.ToLower(item.Name), prefix) {
			matches = append(matches, AutocompleteItem{Command: item.Name, Description: item.Summary})
		}
	}
	return matches
}

func (m *tuiModel) commandsForAutocomplete(prefix string) []AutocompleteItem {
	items := filterCommands(prefix)
	available := make([]AutocompleteItem, 0, len(items))
	for _, item := range items {
		if spec := lookupBuiltinCommand(item.Command); spec != nil && (!m.taskBusy() || spec.AvailableDuringTask) &&
			(item.Command != "/fast" || m.supportsFastMode()) {
			available = append(available, item)
		}
	}
	return available
}

func (m *tuiModel) taskBusy() bool {
	return m.run.busy()
}

// lookupBuiltinCommand returns the registered command for a slash command name.
func lookupBuiltinCommand(name string) *slashcmd.Command {
	name = strings.ToLower(strings.TrimSpace(name))
	for i := range builtinCommands {
		if builtinCommands[i].Name == name {
			return &builtinCommands[i]
		}
	}
	return nil
}

// isKnownSlashCommand reports whether the first token of text is a registered command.
// Anything else that merely starts with "/" is a normal prompt, so pasted absolute
// paths are sent to the model instead of failing as an unknown command.
func isKnownSlashCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	if strings.ToLower(fields[0]) == "/memory" {
		return true
	}
	return lookupBuiltinCommand(fields[0]) != nil
}

func (m *tuiModel) slashCommandUnavailable(raw string) string {
	if !m.taskBusy() {
		return ""
	}
	parts := strings.Fields(raw)
	if len(parts) == 0 {
		return ""
	}
	name := strings.ToLower(parts[0])
	if name == "/plan" {
		// The toggle checks Core's state before trusting the local busy flag.
		return ""
	}
	spec := lookupBuiltinCommand(name)
	if spec != nil && spec.AvailableDuringTask {
		return subcommandUnavailableDuringTask(name, parts)
	}
	if spec != nil && spec.BlockedDuringTask != "" {
		return spec.BlockedDuringTask
	}
	return fmt.Sprintf("`%s` is unavailable while a task is running. Interrupt the task or wait for it to finish.", name)
}

// subcommandUnavailableDuringTask reports the remaining task-time restrictions of
// commands that stay available, so a read-only subcommand can run mid-task.
func subcommandUnavailableDuringTask(name string, parts []string) string {
	switch name {
	case "/mcp":
		if len(parts) == 1 || strings.EqualFold(parts[1], "list") {
			return ""
		}
		return "Only `/mcp list` is available while a task is running."
	case "/memory":
		if len(parts) == 1 {
			return ""
		}
		switch strings.ToLower(parts[1]) {
		case "add", "remove", "clear":
			return "Workspace memory changes are unavailable while a task is running."
		}
	}
	return ""
}

// commandNeedsSession reports whether a slash command operates on a persisted session.
// Draft sessions keep these commands unavailable until the first message is sent;
// commands marked DraftOK either defer their change to the first message or have
// nothing to act on yet.
func commandNeedsSession(name string) bool {
	spec := lookupBuiltinCommand(name)
	return spec != nil && spec.NeedsSession && !spec.DraftOK
}

// handleSlashCommand executes slash commands entered by the user.
func (m *tuiModel) handleSlashCommand(raw string) (tea.Model, tea.Cmd) {
	if reason := m.slashCommandUnavailable(raw); reason != "" {
		m.addSystemEntry(reason)
		return m, nil
	}
	parts := strings.Fields(raw)
	if len(parts) == 0 {
		return m, nil
	}
	cmdName := strings.ToLower(parts[0])

	if m.sessionID == "" && commandNeedsSession(cmdName) {
		m.addSystemEntry("No session yet — send a message first.")
		return m, nil
	}

	switch cmdName {
	case "/goal":
		return m.handleGoalCommand(raw)
	case "/exit":
		m.cancelMCPAuthentication(false)
		return m, tea.Quit

	case "/help":
		return m.openHelpModal()

	case "/new":
		if m.taskBusy() {
			m.addSystemEntry("Cannot start a new session while a task is running.")
			return m, nil
		}
		return m.startDraftSession()

	case "/clear":
		m.entries = nil
		m.run.resetStream()
		m.run.resetReasoning()
		m.view.invalidateLive()
		m.view.windowedTail = false
		m.viewport.SetContent("")
		m.scrolledUp = false
		m.answer = answerScroll{}
		m.clearTranscriptSelection()
		m.view.invalidateBlocks()
		m.updateLayout()
		return m, nil

	case "/thought":
		return m.toggleReasoningExpansion()

	case "/theme":
		if len(parts) > 1 {
			target := strings.ToLower(parts[1])
			m.applyThemeMode(ThemeMode(target))
		} else {
			m.openThemePicker()
		}
		return m, nil

	case "/sessions":
		return m.handleSessionsCommand(parts)
	case "/resume":
		return m.handleResumeCommand(parts)

	case "/drop":
		return m.handleDropCommand(parts)

	case "/detail":
		target := -1
		if len(parts) > 1 {
			n, err := strconv.Atoi(parts[1])
			if err != nil || n < 1 || len(parts) > 2 {
				m.addSystemEntry("Usage: `/detail [positive-index]`.")
				return m, nil
			}
			target = n - 1
		}
		return m.openToolPager(target)

	case "/rewind":
		return m.handleRewindCommand(parts)
	case "/recovery":
		return m.handleRecoveryCommand(parts)
	case "/title":
		return m.handleTitleCommand(parts)
	case "/task-diff":
		if len(parts) > 2 {
			m.addSystemEntry("Usage: /task-diff [executionID]")
			return m, nil
		}
		return m.loadTaskDiff(taskCursor{id: strings.Join(parts[1:], "")}, false)
	case "/diff":
		targetPath := ""
		if len(parts) > 1 {
			targetPath = strings.Join(parts[1:], " ")
		}
		return m.openDiffModal(targetPath)

	case "/review":
		return m.startAnalysis("review", strings.Join(parts[1:], " "))
	case "/diagnose":
		return m.startAnalysis("diagnosis", strings.Join(parts[1:], " "))
	case "/apply":
		if len(parts) != 1 {
			m.addSystemEntry("Usage: /apply")
			return m, nil
		}
		return m.applyAnalysis()
	case "/back":
		return m.returnFromAnalysis()
	case "/mcp":
		return m.handleMCPCommand(parts)
	case "/cancel-queue":
		if len(parts) > 2 || len(parts) == 2 && parts[1] != "all" {
			m.addSystemEntry("Usage: /cancel-queue [all]")
			return m, nil
		}
		if len(parts) == 1 && len(m.run.queuedTurns) > 1 {
			return m.openQueueModal()
		}
		return m.cancelQueuedTurn(len(parts) == 2)

	case "/plan":
		return m.handlePlanCommand(parts)
	case "/permissions":
		return m.handlePermissionsCommand(parts)
	case "/toolchains":
		return m.handleToolchainsCommand(parts)
	case "/login":
		return m.openModelConnections(false)
	case "/logout":
		return m.openModelConnections(true)
	case "/orchestrator":
		return m.openOrchestrator()
	case "/model":
		return m.handleModelCommand(parts)
	case "/export":
		return m.handleExportCommand(parts)
	case "/memory":
		return m.handleMemoryCommand(parts)

	case "/ps":
		if len(parts) != 1 {
			m.addSystemEntry("Usage: /ps")
			return m, nil
		}
		return m.handlePsCommand(parts)

	case "/stop":
		if len(parts) != 1 {
			m.addSystemEntry("Usage: /stop (task) or /stop-cmd <id|all> (commands)")
			return m, nil
		}
		if m.runtime == nil || !m.run.processing || m.run.runningExecution == "" {
			m.addSystemEntry("No running task")
			return m, nil
		}
		accepted, err := m.runtime.PauseRunning(m.boundContext, m.run.runningExecution)
		if err != nil {
			m.addSystemEntry("Failed to pause task: " + err.Error())
		} else if !accepted {
			m.addSystemEntry("Task could not be paused")
		} else {
			m.addSystemEntry("Task pause requested")
		}
		return m, nil
	case "/stop-cmd":
		return m.handleStopCommand(parts)

	case "/logs":
		return m.handleLogsCommand(parts)

	case "/agents":
		return m.handleAgentsCommand(parts)

	case "/effort":
		return m.handleEffortCommand(parts)

	case "/fast":
		return m.handleFastCommand(parts)

	case "/context":
		return m.openInspectorModal(1)

	case "/status":
		return m.openInspectorModal(0)

	case "/compact":
		if m.usage.compacting || m.run.compactInFlight {
			m.addSystemEntry("Already compacting")
			return m, nil
		}
		client, sessionID, bindingGeneration := m.client, m.sessionID, m.bindingGeneration
		m.run.compactInFlight = true
		m.run.compactionQuitRequested = false
		m.usage.beginCompaction("", time.Time{})
		ctx := context.Background()
		if m.planMode {
			ctx = ext.WithExecutionRole(ctx, "planning")
		}
		// Reserve the result's position while the pinned status shows progress.
		entryID := m.addSystemEntry("")
		m.updateLayout()
		return m, func() tea.Msg {
			result, err := client.Compact(ctx, sessionID)
			return compactDoneMsg{entryID: entryID, result: result, err: err, sessionID: sessionID, bindingGeneration: bindingGeneration}
		}

	case "/fork":
		client, sessionID, bindingGeneration := m.client, m.sessionID, m.bindingGeneration
		ctx := m.boundContext
		if ctx == nil {
			ctx = context.Background()
		}
		return m, func() tea.Msg {
			session, err := client.ForkSession(ctx, sessionID)
			return sessionForkedMsg{session: session, sessionID: sessionID, bindingGeneration: bindingGeneration, err: err}
		}

	case "/shortcuts":
		m.modals.open()
		m.modals.shortcuts = true
		m.updateLayout()
		return m, nil
	}

	m.addSystemEntry(fmt.Sprintf("Unknown command: `%s`. Type `/help` for options.", raw))
	return m, nil
}

type helpModalState struct {
	query    string
	items    []slashcmd.Command
	selected int
	scroll   int
}

func (m *tuiModel) availableHelpCommands() []slashcmd.Command {
	items := make([]slashcmd.Command, 0, len(builtinCommands))
	for _, item := range builtinCommands {
		if item.Name == "/fast" && !m.supportsFastMode() {
			continue
		}
		if m.taskBusy() && !item.AvailableDuringTask {
			continue
		}
		items = append(items, item)
	}
	return items
}

func (m *tuiModel) filterHelpCommands(query string) {
	p := m.modals.help
	if p == nil {
		return
	}
	p.query = query
	needle := strings.ToLower(strings.TrimSpace(query))
	all := m.availableHelpCommands()
	if needle == "" {
		p.items = all
	} else {
		filtered := make([]slashcmd.Command, 0, len(all))
		for _, item := range all {
			if strings.Contains(strings.ToLower(item.Name), needle) || strings.Contains(strings.ToLower(item.Summary), needle) {
				filtered = append(filtered, item)
			}
		}
		p.items = filtered
	}
	p.selected = 0
	p.scroll = 0
}

func (m *tuiModel) helpVisibleRows() int {
	if m.layoutReady && m.overlayMaxRows > 0 {
		return clamp(m.overlayMaxRows-6, 3, 12)
	}
	return 10
}

func (m *tuiModel) openHelpModal() (tea.Model, tea.Cmd) {
	m.modals.open()
	m.modals.help = &helpModalState{}
	m.filterHelpCommands("")
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleHelpModalKeyPress(msg tea.KeyPressMsg, keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.help
	if p == nil {
		return m, nil
	}
	rows := m.helpVisibleRows()
	switch keyStr {
	case "esc":
		m.modals.help = nil
		m.updateLayout()
		return m, nil
	case "?":
		if p.query == "" {
			m.modals.open()
			m.modals.shortcuts = true
			m.updateLayout()
			return m, nil
		}
	case "up", "ctrl+p":
		if len(p.items) > 0 {
			p.selected = (p.selected - 1 + len(p.items)) % len(p.items)
			p.scroll = clamp(p.scroll, max(0, p.selected-rows+1), p.selected)
			m.updateLayout()
		}
		return m, nil
	case "down", "ctrl+n":
		if len(p.items) > 0 {
			p.selected = (p.selected + 1) % len(p.items)
			p.scroll = clamp(p.scroll, max(0, p.selected-rows+1), p.selected)
			m.updateLayout()
		}
		return m, nil
	case "pgup":
		if len(p.items) > 0 {
			p.selected = max(0, p.selected-rows)
			p.scroll = clamp(p.scroll, max(0, p.selected-rows+1), p.selected)
			m.updateLayout()
		}
		return m, nil
	case "pgdown":
		if len(p.items) > 0 {
			p.selected = min(len(p.items)-1, p.selected+rows)
			p.scroll = clamp(p.scroll, max(0, p.selected-rows+1), p.selected)
			m.updateLayout()
		}
		return m, nil
	case "ctrl+u":
		m.filterHelpCommands("")
		m.updateLayout()
		return m, nil
	case "backspace":
		if len(p.query) > 0 {
			runes := []rune(p.query)
			m.filterHelpCommands(string(runes[:len(runes)-1]))
			m.updateLayout()
		}
		return m, nil
	case "enter":
		if len(p.items) == 0 || p.selected < 0 || p.selected >= len(p.items) {
			return m, nil
		}
		chosen := p.items[p.selected].Name
		m.modals.help = nil
		m.updateLayout()
		return m.handleSlashCommand(chosen)
	}
	text := msg.Key().Text
	if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
		text = string(msg.Key().Code)
	}
	if text != "" {
		m.filterHelpCommands(p.query + cleanToolInline(text))
		m.updateLayout()
	}
	return m, nil
}

type queueModalState struct {
	selected int
}

func (m *tuiModel) openQueueModal() (tea.Model, tea.Cmd) {
	if len(m.run.queuedTurns) == 0 {
		m.addSystemEntry("No queued tasks")
		return m, nil
	}
	m.modals.open()
	m.modals.queue = &queueModalState{selected: len(m.run.queuedTurns) - 1}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleQueueModalKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.queue
	if p == nil {
		return m, nil
	}
	n := len(m.run.queuedTurns)
	if n == 0 {
		m.modals.queue = nil
		m.updateLayout()
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.queue = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		p.selected = (p.selected - 1 + n) % n
		m.updateLayout()
		return m, nil
	case "down", "j":
		p.selected = (p.selected + 1) % n
		m.updateLayout()
		return m, nil
	case "a":
		m.modals.queue = nil
		m.updateLayout()
		return m.cancelQueuedTurn(true)
	case "enter":
		idx := clamp(p.selected, 0, n-1)
		execID := m.run.queuedTurns[idx].ExecutionID
		m.modals.queue = nil
		m.updateLayout()
		return m.cancelQueuedTurnByID(execID, false)
	}
	return m, nil
}

func (m *tuiModel) cancelQueuedTurn(all bool) (tea.Model, tea.Cmd) {
	if len(m.run.queuedTurns) == 0 {
		m.addSystemEntry("No queued tasks")
		return m, nil
	}
	target := m.run.queuedTurns[len(m.run.queuedTurns)-1]
	return m.cancelQueuedTurnByID(target.ExecutionID, all)
}

func (m *tuiModel) cancelQueuedTurnByID(executionID string, all bool) (tea.Model, tea.Cmd) {
	if len(m.run.queuedTurns) == 0 {
		m.addSystemEntry("No queued tasks")
		return m, nil
	}
	if m.run.cancelingQueuedExecution != "" {
		m.addSystemEntry("Already cancelling")
		return m, nil
	}
	if m.runtime == nil || executionID == "" {
		m.addSystemEntry("Queued task not ready yet")
		return m, nil
	}
	ids := []string{executionID}
	if all {
		ids = nil
		for _, q := range m.run.queuedTurns {
			if q.ExecutionID != "" {
				ids = append(ids, q.ExecutionID)
			}
		}
	}
	m.run.cancelingQueuedExecution = executionID
	entryID := m.addSystemEntry("Cancelling queued task")
	m.updateLayout()
	runtime := m.runtime
	bindingGeneration := m.bindingGeneration
	ctx := m.boundContext
	if ctx == nil {
		ctx = context.Background()
	}
	return m, func() tea.Msg {
		if all {
			removed, err := runtime.CancelWaitingTurns(ctx, ids)
			return queuedTurnCancelledMsg{entryID: entryID, executionID: executionID, bindingGeneration: bindingGeneration, err: err, removed: removed}
		}
		err := runtime.CancelQueuedTurn(ctx, executionID)
		return queuedTurnCancelledMsg{entryID: entryID, executionID: executionID, bindingGeneration: bindingGeneration, err: err}
	}
}

const questionPendingNotice = "Answer or press Esc to stop"

func (m *tuiModel) noteQuestionPending() (tea.Model, tea.Cmd) {
	if len(m.entries) == 0 || m.entries[len(m.entries)-1].Kind != KindSystem || m.entries[len(m.entries)-1].Text != questionPendingNotice {
		m.addSystemEntry(questionPendingNotice)
		m.updateLayout()
	}
	return m, nil
}

func (m *tuiModel) discardPausedTask(source discardSource) (tea.Model, tea.Cmd) {
	if m.run.discardInFlight {
		return m, nil
	}
	if m.runtime == nil {
		m.addSystemEntry("Paused-task management is unavailable.")
		m.updateLayout()
		return m, nil
	}
	m.run.discardInFlight = true
	entryID := m.addSystemEntry("Discarding paused task")
	m.updateLayout()
	runtime := m.runtime
	bindingGeneration := m.bindingGeneration
	return m, func() tea.Msg {
		discarded, err := runtime.DiscardPaused(context.Background())
		return taskDiscardedMsg{entryID: entryID, source: source, discarded: discarded, err: err, bindingGeneration: bindingGeneration}
	}
}

func (m *tuiModel) settleQueuedTurnCancellation(msg queuedTurnCancelledMsg) {
	if m.run.cancelingQueuedExecution == msg.executionID {
		m.run.cancelingQueuedExecution = ""
	}

	if msg.err == nil && msg.removed != nil {
		for _, id := range msg.removed {
			m.settleTerminalTurn(id, core.TaskCancelled)
		}
		m.finishSystemEntry(msg.entryID, fmt.Sprintf("Cancelled %d queued tasks", len(msg.removed)))
		m.updateLayout()
		return
	}
	removeQueuedTurn := func() {
		for i, item := range m.run.queuedTurns {
			if item.ExecutionID == msg.executionID {
				m.run.queuedTurns = append(m.run.queuedTurns[:i], m.run.queuedTurns[i+1:]...)
				break
			}
		}
	}
	updateEntry := func(kind EntryKind, suffix string) {
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].Kind == KindQueued && m.entries[i].ToolCallID == msg.executionID {
				m.entries[i].Kind = kind
				m.entries[i].ToolCallID = msg.executionID
				if suffix != "" {
					m.entries[i].Text += suffix
				}
				m.view.invalidateBlocks()
				break
			}
		}
	}

	switch {
	case msg.err == nil:
		removeQueuedTurn()
		updateEntry(KindQueued, " (cancelled)")
		m.finishSystemEntry(msg.entryID, "Queued task cancelled")
	case errors.Is(msg.err, core.ErrTurnNotFound):
		removeQueuedTurn()
		updateEntry(KindUser, "")
		m.finishSystemEntry(msg.entryID, "Task no longer queued")
	case errors.Is(msg.err, core.ErrQueuedTurnStarted):
		m.finishSystemEntry(msg.entryID, "Task already started · Cannot cancel from queue")
	default:
		m.finishSystemEntry(msg.entryID, "Failed to cancel queued task: "+msg.err.Error())
	}
	m.updateLayout()
}

func (m *tuiModel) addSystemEntry(text string) string {
	now := time.Now()
	id := m.nextEntryID("sys")
	m.entries = append(m.entries, TranscriptEntry{
		ID: id, Kind: KindSystem, Text: text, Timestamp: now,
	})
	m.refreshViewportContent()
	return id
}

// A tool event or another notice can arrive while a command is pending.
func (m *tuiModel) finishSystemEntry(id, text string) {
	if id != "" {
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].ID == id && m.entries[i].Kind == KindSystem {
				m.entries[i].Text = text
				m.view.invalidateEntry(i)
				m.refreshViewportContent()
				return
			}
		}
	}
	m.addSystemEntry(text)
}

const (
	ExportFormatMarkdown ExportFormat = iota
	ExportFormatHTML
	ExportFormatJSONL
)
