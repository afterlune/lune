package tui

import (
	"context"
	"fmt"
	"io"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/resume"
)

// The startup picker runs before account setup or workspace initialization.
type resumePicker struct {
	*tuiModel
	all   bool
	width int
}

func PickSession(workspace string, all bool, input io.Reader, output io.Writer) (resume.Target, error) {
	m := &resumePicker{tuiModel: &tuiModel{workspace: workspace}, all: all, width: 80}
	defer m.modals.close()
	_, err := tea.NewProgram(m, tea.WithInput(input), tea.WithOutput(output)).Run()
	if err != nil || m.switchRequest == nil {
		return resume.Target{}, err
	}
	return m.switchRequest.To, nil
}

func (p *resumePicker) Init() tea.Cmd { return p.loadSessions(p.all, "") }
func (p *resumePicker) View() tea.View {
	view := tea.NewView(renderSessionsModal(p.tuiModel, p.width))
	view.AltScreen = true
	return view
}
func (p *resumePicker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		p.width = max(1, msg.Width-2)
		p.overlayMaxRows = max(1, msg.Height)
	case sessionsLoadedMsg:
		_, cmd = p.sessionsLoaded(msg)
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return p, tea.Quit
		}
		_, cmd = p.handleSessionsModalKeyPress(msg, msg.String())
		if !p.modals.sessions.open {
			return p, tea.Quit
		}
	}
	return p, cmd
}

type sessionsLoadedMsg struct {
	ctx     context.Context
	items   []core.Session
	skipped int
	err     error
	all     bool
}

func (m *tuiModel) loadSessions(all bool, prefix string) tea.Cmd {
	m.modals.open()
	m.modals.sessions = sessionsModalState{open: true, all: all, prefix: prefix}
	m.input.autocompleteOpen = false
	return m.ensureSessionList()
}

func (m *tuiModel) switchSessionScope() tea.Cmd {
	s := &m.modals.sessions
	s.prefix = "" // A manual switch cancels direct prefix selection.
	s.all = !s.all
	s.sessionList, s.other = s.other, s.sessionList
	m.filterSessions()
	return m.ensureSessionList()
}

func (m *tuiModel) ensureSessionList() tea.Cmd {
	s := &m.modals.sessions
	m.updateLayout()
	if s.loaded || s.cancel != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	workspace, client, all := m.workspace, m.client, s.all
	return func() tea.Msg {
		msg := sessionsLoadedMsg{ctx: ctx, all: all}
		if !all && client != nil {
			msg.items, msg.err = resume.Local(ctx, client)
		} else {
			msg.items, msg.skipped, msg.err = resume.List(ctx, workspace, all)
		}
		return msg
	}
}

func (m *tuiModel) sessionsLoaded(msg sessionsLoadedMsg) (tea.Model, tea.Cmd) {
	s := &m.modals.sessions
	if msg.ctx.Err() != nil || !s.open {
		return m, nil
	}
	list := &s.sessionList
	if msg.all != s.all {
		list = &s.other
	}
	list.stop()
	list.loaded = msg.err == nil
	list.skipped, list.items = msg.skipped, msg.items
	list.notice = ""
	if msg.err != nil {
		list.notice = msg.err.Error()
	}
	// Completing a background query only warms its own tab.
	if msg.all != s.all {
		return m, nil
	}
	if prefix := s.prefix; prefix != "" && msg.err == nil {
		s.prefix = ""
		target, err := resume.Resolve(msg.items, prefix)
		if err == nil {
			return m.selectSession(target)
		}
		s.notice = err.Error()
		s.filter = prefix
	}
	m.filterSessions()
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) selectSession(target resume.Target) (tea.Model, tea.Cmd) {
	if target.RequiresRebind {
		m.modals.sessions.notice = fmt.Sprintf("Workspace changed. Run `lune resume --rebind %s -C %q`; approvals and path grants will be cleared.", target.ID, target.Workspace)
		m.updateLayout()
		return m, nil
	}
	m.modals.close()
	if m.client != nil {
		if m.taskBusy() && (!m.run.streamOffline || target.Workspace != "" && target.Workspace != m.workspace) {
			m.addSystemEntry("Cannot switch sessions while a task is running.")
			return m, nil
		}
		if target.Workspace == m.workspace || target.Workspace == "" {
			if target.ID == m.sessionID {
				m.addSystemEntry("Already in session: " + target.ID)
				m.updateLayout()
				return m, nil
			}
			return m.switchToSession(target.ID)
		}
		if err := m.flushQuestionDraft(context.Background()); err != nil {
			m.addSystemEntry("Could not save question draft: " + err.Error())
			return m, nil
		}
	}
	m.switchRequest = &resume.Switch{From: resume.Target{Workspace: m.workspace, ID: m.sessionID}, To: target}
	return m, tea.Quit
}
