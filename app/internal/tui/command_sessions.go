package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/resume"
	"github.com/afterlune/lune/app/internal/settings"
)

func (m *tuiModel) startDraftSession() (tea.Model, tea.Cmd) {
	if err := m.flushQuestionDraft(context.Background()); err != nil {
		m.addSystemEntry("Could not save question draft; staying in the current session: " + err.Error())
		m.updateLayout()
		return m, nil
	}
	if m.runtime != nil {
		if err := m.runtime.Close(context.Background()); err != nil {
			m.addSystemEntry("Failed to close the current session: " + err.Error())
			return m, nil
		}
	}
	if m.run.runtimeCancel != nil {
		m.run.runtimeCancel()
		m.run.runtimeCancel = nil
	}
	m.replaceSessionBinding()

	model, profile := m.currentModel, m.currentModelProfile
	effort := m.reasoningEffort
	orchestrator := m.orchestrator
	budget := m.currentSessionBudgetSettings()

	m.roundsCollapsedByUser = false
	m.resetSessionState()
	m.sessionID = ""
	m.permissionMode, m.planPermission = settings.PermissionPresets(core.SessionSettings{})
	m.pendingPlanPermission = ""
	m.pendingPermission = ""
	m.runtime = nil
	m.sessionTitle = ""
	m.pendingTitle = ""
	m.currentModel, m.currentModelProfile = model, profile
	m.reasoningEffort = effort
	m.orchestrator = orchestrator
	m.setSessionBudgetFields(budget)
	if m.client != nil && m.settingsStore != nil {
		m.setProfile(m.client.DefaultModelProfile())
		m.reasoningEffort = settings.DefaultReasoningEffort
		m.fastMode = false
		m.sessionContextWindow = nil
		m.sessionMaxOutputTokens = nil
		m.sessionReserveOutput = nil
		m.sessionAutoCompact = nil
		m.sessionAutoCompactThreshold = nil
		m.applyLastSessionDefaults()
	}
	m.refreshMainContextWindow()
	m.updateLayout()
	m.addSystemEntry("New session")
	return m, nil
}

type compactDoneMsg struct {
	entryID           string
	result            core.CompactionResult
	err               error
	sessionID         string
	bindingGeneration uint64
}

type sessionForkedMsg struct {
	session           core.Session
	sessionID         string
	bindingGeneration uint64
	err               error
}

type taskDiscardedMsg struct {
	entryID           string
	source            discardSource
	discarded         bool
	err               error
	bindingGeneration uint64
}

type discardSource uint8

const (
	discardSourcePausedTask discardSource = iota
	discardSourceModelRecovery
)

type queuedTurnCancelledMsg struct {
	removed           []string
	entryID           string
	executionID       string
	bindingGeneration uint64
	err               error
}

// handleResumeCommand handles switching to a session by ID/prefix or opening the modal.
func (m *tuiModel) handleResumeCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.taskBusy() {
		m.addSystemEntry("Cannot switch sessions while a task is running. Cancel or wait for it to finish.")
		return m, nil
	}
	if m.client == nil {
		m.addSystemEntry("Session management unavailable.")
		return m, nil
	}
	if len(parts) >= 2 && parts[1] == "--all" && len(parts) <= 3 {
		prefix := ""
		if len(parts) == 3 {
			prefix = parts[2]
		}
		return m, m.loadSessions(true, prefix)
	}
	if len(parts) > 2 {
		m.addSystemEntry("Usage: `/resume [--all] [session-id|prefix]`.")
		return m, nil
	}
	if len(parts) < 2 {
		return m.openSessionsModal()
	}
	targetPrefix := parts[1]
	targetID, matches, err := m.resolveSessionID(targetPrefix)
	if err != nil {
		m.addSystemEntry("Failed to query sessions: " + err.Error())
		return m, nil
	}
	if targetID == "" {
		if len(matches) == 0 {
			m.addSystemEntry(fmt.Sprintf("No session found matching prefix `%s`.", targetPrefix))
			return m, nil
		}
		var ids []string
		for _, match := range matches {
			short := match.ID
			if len(short) > 12 {
				short = short[:12]
			}
			ids = append(ids, short)
		}
		m.addSystemEntry(fmt.Sprintf("Prefix `%s` is ambiguous. Matches: %s", targetPrefix, strings.Join(ids, ", ")))
		return m, nil
	}

	if targetID == m.sessionID {
		m.addSystemEntry("Already in session: " + targetID)
		return m, nil
	}

	return m.switchToSession(targetID)
}

// openSessionsModalWithFilter queries workspace sessions and opens the modal with an optional pre-set filter.
func (m *tuiModel) openSessionsModalWithFilter(filter string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Session management unavailable.")
		return m, nil
	}
	sessions, err := resume.Local(context.Background(), m.client)
	if err != nil {
		m.addSystemEntry("Failed to query sessions: " + err.Error())
		return m, nil
	}
	m.modals.open()
	m.modals.sessions = sessionsModalState{open: true, filter: strings.TrimSpace(filter), sessionList: sessionList{items: sessions, loaded: true}}
	m.input.autocompleteOpen = false
	m.filterSessions()
	m.modals.sessions.index = 0
	for i, s := range m.modals.sessions.filtered {
		if s.ID == m.sessionID {
			m.modals.sessions.index = i
			break
		}
	}
	m.updateLayout()
	return m, nil
}

// openSessionsModal queries workspace sessions and displays the interactive session switcher modal.
func (m *tuiModel) openSessionsModal() (tea.Model, tea.Cmd) {
	return m.openSessionsModalWithFilter("")
}

func (m *tuiModel) resolveSessionID(prefix string) (string, []core.Session, error) {
	ctx := context.Background()
	if _, err := m.client.GetSession(ctx, prefix); err == nil {
		return prefix, nil, nil
	}
	sessions, err := resume.Local(ctx, m.client)
	if err != nil {
		return "", nil, err
	}
	var matches []core.Session
	for _, session := range sessions {
		if strings.HasPrefix(strings.ToLower(session.ID), strings.ToLower(prefix)) {
			matches = append(matches, session)
		}
	}
	if len(matches) == 1 {
		return matches[0].ID, matches, nil
	}
	return "", matches, nil
}

// handleDropCommand deletes a saved session matching the target prefix or ID.
func (m *tuiModel) handleDropCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.taskBusy() {
		m.addSystemEntry("Cannot delete sessions while a task is running.")
		return m, nil
	}
	if m.client == nil {
		m.addSystemEntry("Session management unavailable.")
		return m, nil
	}
	if len(parts) < 2 {
		mod, cmd := m.openSessionsModal()
		if m.modals.sessions.open {
			m.modals.sessions.deleteMode = true
			m.modals.sessions.index = -1
			for i, session := range m.modals.sessions.filtered {
				if session.ID != m.sessionID {
					m.modals.sessions.index = i
					break
				}
			}
			if m.modals.sessions.index < 0 {
				m.addSystemEntry("No other sessions")
			}
			m.updateLayout()
		}
		return mod, cmd
	}
	targetPrefix := parts[1]
	targetID, matches, err := m.resolveSessionID(targetPrefix)
	if err != nil {
		m.addSystemEntry("Failed to query sessions: " + err.Error())
		return m, nil
	}
	if targetID == "" {
		if len(matches) == 0 {
			m.addSystemEntry(fmt.Sprintf("No session found matching prefix `%s`.", targetPrefix))
			return m, nil
		}
		mod, cmd := m.openSessionsModal()
		if m.modals.sessions.open {
			m.modals.sessions.deleteMode = true
			m.modals.sessions.index = -1
			for i, session := range m.modals.sessions.filtered {
				if session.ID != m.sessionID {
					m.modals.sessions.index = i
					break
				}
			}
			m.updateLayout()
		}
		return mod, cmd
	}

	if targetID == m.sessionID {
		m.addSystemEntry("Cannot delete currently active session. Switch to another session first with `/resume`.")
		return m, nil
	}

	mod, cmd := m.openSessionsModalWithFilter("")
	if !m.modals.sessions.open {
		return mod, cmd
	}
	m.modals.sessions.deleteMode = true
	for i, session := range m.modals.sessions.filtered {
		if session.ID == targetID {
			m.modals.sessions.index = i
			m.modals.sessions.deletingID = targetID
			m.modals.sessions.confirmDelete = true
			break
		}
	}
	if !m.modals.sessions.confirmDelete {
		m.addSystemEntry("Session is no longer available to delete: " + targetID)
	}
	m.updateLayout()
	return mod, cmd
}

// filterSessions updates sessionsFiltered according to the current sessionsFilter.
func (m *tuiModel) filterSessions() {
	query := strings.ToLower(strings.TrimSpace(m.modals.sessions.filter))
	if query == "" {
		m.modals.sessions.filtered = m.modals.sessions.items
	} else {
		var matches []core.Session
		for _, s := range m.modals.sessions.items {
			if strings.Contains(strings.ToLower(s.ID), query) || strings.Contains(strings.ToLower(s.Title), query) || strings.Contains(strings.ToLower(s.Workspace), query) {
				matches = append(matches, s)
			}
		}
		m.modals.sessions.filtered = matches
	}
	if m.modals.sessions.index >= len(m.modals.sessions.filtered) {
		m.modals.sessions.index = max(0, len(m.modals.sessions.filtered)-1)
	}
}

// switchToSession switches to the specified session runtime and refreshes TUI state.
func (m *tuiModel) switchToSession(targetID string) (tea.Model, tea.Cmd) {
	if m.taskBusy() && !m.run.streamOffline {
		m.addSystemEntry("Cannot switch sessions while a task is running. Cancel or wait for it to finish.")
		return m, nil
	}
	ctx := context.Background()
	if err := m.bindSessionRuntime(ctx, targetID); err != nil {
		m.addSystemEntry("Failed to open session: " + err.Error())
		m.updateLayout()
		return m, nil
	}
	if m.occupied {
		return m, nil
	}
	m.addSystemEntry("Resumed session: " + targetID)
	return m, m.subscribeRuntimeEvents()
}

// handleSessionsCommand handles the /sessions command.
func (m *tuiModel) handleSessionsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Session management unavailable.")
		return m, nil
	}
	query := ""
	if len(parts) > 1 {
		query = strings.TrimSpace(strings.Join(parts[1:], " "))
	}
	mod, cmd := m.openSessionsModalWithFilter(query)
	if m.modals.sessions.open {
		m.modals.sessions.readOnly = m.taskBusy()
		m.updateLayout()
	}
	return mod, cmd
}

type titleModalState struct {
	value string
}

func (m *tuiModel) openTitleModal() (tea.Model, tea.Cmd) {
	m.modals.open()
	m.modals.title = &titleModalState{value: m.sessionTitle}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) applySessionTitle(newTitle string) {
	newTitle = strings.TrimSpace(newTitle)
	if m.sessionID == "" {
		m.pendingTitle = newTitle
		m.sessionTitle = newTitle
		m.updateLayout()
		m.addSystemEntry(fmt.Sprintf("Title · `%s`", newTitle))
		return
	}
	if m.client != nil {
		if err := m.client.SetSessionTitle(context.Background(), m.sessionID, newTitle); err != nil {
			m.addSystemEntry("Failed to set session title: " + err.Error())
			return
		}
	}
	m.sessionTitle = newTitle
	m.updateLayout()
	m.addSystemEntry(fmt.Sprintf("Title · `%s`", newTitle))
}

func (m *tuiModel) handleTitleModalKeyPress(msg tea.KeyPressMsg, keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.title
	if p == nil {
		return m, nil
	}
	switch keyStr {
	case "esc":
		m.modals.title = nil
		m.updateLayout()
		return m, nil
	case "enter":
		value := p.value
		m.modals.title = nil
		m.applySessionTitle(value)
		return m, nil
	case "ctrl+u":
		p.value = ""
		m.updateLayout()
		return m, nil
	case "backspace":
		if len(p.value) > 0 {
			runes := []rune(p.value)
			p.value = string(runes[:len(runes)-1])
			m.updateLayout()
		}
		return m, nil
	default:
		text := msg.Key().Text
		if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
			text = string(msg.Key().Code)
		}
		if text != "" {
			p.value += cleanToolInline(text)
			m.updateLayout()
		}
		return m, nil
	}
}

// handleTitleCommand handles the /title command.
func (m *tuiModel) handleTitleCommand(parts []string) (tea.Model, tea.Cmd) {
	if len(parts) > 1 {
		m.applySessionTitle(strings.Join(parts[1:], " "))
		return m, nil
	}
	return m.openTitleModal()
}
