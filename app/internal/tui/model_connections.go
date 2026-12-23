package tui

import (
	"context"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/modelauth"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

// ModelConnections connects the terminal UI to the application's account manager.
type ModelConnections struct {
	Refreshed <-chan error
	Manager   *modelauth.Manager
	Reload    func(context.Context) error
}

type connectionOption struct {
	label string
	kind  modelauth.Kind
	id    string
	model string
	link  string
}

type connectionScreen struct {
	reconnectID string
	connections ModelConnections
	ctx         context.Context
	cancel      context.CancelFunc
	logout      bool
	options     []connectionOption
	modelQuery  string
	cursor      int
	waitURL     string
	message     string
	pending     *modelauth.Pending
	busy        bool
	done        bool
	profile     string
}

type connectionResult struct {
	screen   *connectionScreen
	accounts []modelauth.Account
	attempt  *modelauth.Attempt
	pending  *modelauth.Pending
	profile  string
	notice   string
	loaded   bool
	done     bool
	err      error
}

func newConnectionScreen(connections ModelConnections, logout bool) *connectionScreen {
	ctx, cancel := context.WithCancel(context.Background())
	return &connectionScreen{connections: connections, ctx: ctx, cancel: cancel, logout: logout, busy: true}
}

func (s *connectionScreen) Init() tea.Cmd {
	return func() tea.Msg {
		accounts, err := s.connections.Manager.Accounts(s.ctx)
		return connectionResult{screen: s, accounts: accounts, loaded: true, err: err}
	}
}

// RunModelSetup lets users connect an account before opening a Core session.
func RunModelSetup(connections ModelConnections, in io.Reader, out io.Writer) (string, error) {
	screen := newConnectionScreen(connections, false)
	defer screen.cancel()
	_, err := tea.NewProgram(screen, tea.WithInput(in), tea.WithOutput(out)).Run()
	if err != nil || screen.profile == "" {
		return "", err
	}
	return screen.message, nil
}

func (s *connectionScreen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch value := msg.(type) {
	case connectionResult:
		if value.screen != s {
			return s, nil
		}
		return s, s.apply(value)
	case tea.KeyPressMsg:
		switch value.String() {
		case "esc", "ctrl+c":
			// Credential persistence and config reload must finish together.
			if s.busy && s.waitURL == "" && s.pending != nil {
				return s, nil
			}
			s.cancel()
			s.done = true
			return s, tea.Quit
		case "up", "down", "pgup", "pgdown":
			delta := map[string]int{"up": -1, "down": 1, "pgup": -10, "pgdown": 10}[value.String()]
			s.cursor = max(0, min(s.cursor+delta, len(s.visibleOptions())-1))
		case "backspace":
			if s.pending != nil && !s.busy && s.modelQuery != "" {
				runes := []rune(s.modelQuery)
				s.modelQuery = string(runes[:len(runes)-1])
				s.cursor = 0
			}
		case "enter":
			if !s.busy && len(s.visibleOptions()) > 0 {
				return s, s.selectOption(s.visibleOptions()[s.cursor])
			}
		default:
			if s.pending != nil && !s.busy && value.Text != "" && !value.Mod.Contains(tea.ModCtrl) {
				s.modelQuery += value.Text
				s.cursor = 0
			}
		}
	}
	return s, nil
}

func (s *connectionScreen) visibleOptions() []connectionOption {
	if s.modelQuery == "" {
		return s.options
	}
	var matches []connectionOption
	query := strings.ToLower(s.modelQuery)
	for _, option := range s.options {
		if strings.Contains(strings.ToLower(option.label+" "+option.model), query) {
			matches = append(matches, option)
		}
	}
	return matches
}

func (s *connectionScreen) apply(value connectionResult) tea.Cmd {
	s.busy = false
	s.message = value.notice
	if value.err != nil {
		s.message = value.err.Error()
	}
	if value.loaded {
		s.options = nil
		for _, account := range value.accounts {
			label := account.Kind.Label()
			if account.Label != "" && account.Label != label {
				label += " · " + terminaltext.Sanitize(account.Label)
			}
			if s.logout {
				if account.Connected {
					s.options = append(s.options, connectionOption{label: "Sign out of " + label, id: account.ID})
				}
			} else {
				s.options = append(s.options, connectionOption{label: "Reconnect " + label, kind: account.Kind, id: account.ID})
			}
		}
		if !s.logout && s.reconnectID == "" {
			s.options = append(s.options, connectionOption{label: "Use ChatGPT plan", kind: modelauth.ChatGPT},
				connectionOption{label: "Connect OpenRouter", kind: modelauth.OpenRouter},
				connectionOption{label: "Manage ChatGPT usage", link: modelauth.ChatGPTUsageURL},
				connectionOption{label: "Manage OpenRouter keys", link: modelauth.OpenRouterKeysURL})
		}
		return nil
	}
	if value.attempt != nil {
		if s.ctx.Err() != nil {
			value.attempt.Close()
			return nil
		}
		s.busy, s.waitURL = true, value.attempt.URL()
		attempt := value.attempt
		return tea.Batch(
			func() tea.Msg { _ = openModelBrowser(s.ctx, attempt.URL()); return nil },
			func() tea.Msg {
				ctx, cancel := context.WithTimeout(s.ctx, 5*time.Minute)
				defer cancel()
				pending, err := attempt.Finish(ctx)
				return connectionResult{screen: s, pending: pending, err: err}
			},
		)
	}
	s.waitURL = ""
	if value.pending != nil {
		s.pending, s.options, s.cursor, s.modelQuery = value.pending, nil, 0, ""
		account := value.pending.Account()
		for index, item := range account.Models {
			label := cleanModelName(item.Name, item.ID, "")
			if item.ID == account.Selected {
				s.cursor = index
			}
			s.options = append(s.options, connectionOption{label: label, model: item.ID})
		}
		return nil
	}
	if value.done && value.err == nil {
		s.done, s.profile = true, value.profile
		if s.connections.Reload == nil {
			return tea.Quit
		}
	}
	return nil
}

func (s *connectionScreen) selectOption(option connectionOption) tea.Cmd {
	if option.link != "" {
		s.message = option.link
		return func() tea.Msg { _ = openModelBrowser(s.ctx, option.link); return nil }
	}
	s.busy = true
	pending := s.pending
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(s.ctx, 45*time.Second)
		defer cancel()
		result := connectionResult{screen: s}
		if s.logout {
			result.notice, result.err = s.connections.Manager.Logout(ctx, option.id)
			result.done = true
		} else if pending != nil {
			account, saved, err := s.connections.Manager.Save(ctx, pending, option.model)
			result.err, result.done = err, true
			if err == nil {
				result.profile = account.ProfileID(option.model)
				result.notice = "Connected · " + account.Kind.Label()
				if !saved {
					result.notice += " · Available in this process only (credentials could not be saved securely)"
				}
			}
		} else {
			result.attempt, result.err = s.connections.Manager.Start(ctx, option.kind, option.id)
			if ctx.Err() != nil && result.attempt != nil {
				result.attempt.Close()
				result.attempt = nil
			}
		}
		if result.done && result.err == nil && s.connections.Reload != nil {
			result.err = s.connections.Reload(ctx)
		}
		return result
	}
}

func (s *connectionScreen) View() tea.View {
	var text strings.Builder
	text.WriteString("Lune · Model connections\n\n")
	if s.waitURL != "" {
		text.WriteString("Complete authorization in your browser. If it did not open, open this link:\n")
		text.WriteString(s.waitURL + "\n")
	} else if s.busy {
		text.WriteString("Updating model connections…\n")
	} else {
		options := s.visibleOptions()
		if s.pending != nil {
			text.WriteString("Choose a model · " + s.pending.Account().Kind.Label() + "\n")
			text.WriteString("Search: " + terminaltext.Sanitize(s.modelQuery) + "\n\n")
		}
		start := max(0, min(s.cursor-5, len(options)-10))
		for i := start; i < min(start+10, len(options)); i++ {
			marker := "  "
			if i == s.cursor {
				marker = "› "
			}
			text.WriteString(marker + options[i].label + "\n")
		}
		if len(options) == 0 {
			if s.logout {
				text.WriteString("No connected model accounts.\n")
			} else if s.reconnectID != "" {
				text.WriteString("The saved ChatGPT registration is unavailable.\n")
			} else {
				text.WriteString("No matching models.\n")
			}
		}
	}
	if s.message != "" {
		text.WriteString("\n" + terminaltext.Sanitize(s.message) + "\n")
	}
	text.WriteString("\n↑↓ Select · Enter Confirm · Esc Back")
	view := tea.NewView(text.String())
	view.AltScreen = true
	return view
}

func openModelBrowser(ctx context.Context, address string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", address).Run()
	case "windows":
		return exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", address).Run()
	default:
		return exec.CommandContext(ctx, "xdg-open", address).Run()
	}
}

func (m *tuiModel) openModelConnections(logout bool) (tea.Model, tea.Cmd) {
	if m.modelConnections.Manager == nil {
		m.addSystemEntry("Model login is unavailable in this terminal.")
		return m, nil
	}
	if m.taskBusy() || m.hasPausedTask() {
		m.addSystemEntry("Finish or discard the current task before managing model connections.")
		return m, nil
	}
	m.connectionScreen = newConnectionScreen(m.modelConnections, logout)
	return m, m.connectionScreen.Init()
}

func (m *tuiModel) updateModelConnections(msg tea.Msg) (bool, tea.Cmd) {
	screen := m.connectionScreen
	if event, ok := msg.(connectionResult); ok && (screen == nil || event.screen != screen) {
		if event.attempt != nil {
			event.attempt.Close()
		}
		return true, nil
	}
	if screen == nil {
		return false, nil
	}
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg, connectionResult:
	default:
		return false, nil
	}
	_, cmd := screen.Update(msg)
	if !screen.done {
		return true, cmd
	}
	screen.cancel()
	m.connectionScreen = nil
	if screen.profile != "" && screen.reconnectID == "" {
		if m.sessionID == "" {
			m.orchestrator.Enabled = false
			m.pendingModelProfile = screen.profile
			m.currentModelProfile = screen.profile
		} else if err := applySessionModelProfile(context.Background(), m.client, m.sessionID, screen.profile); err != nil {
			m.addSystemEntry("Connected, but could not switch models: " + err.Error())
		} else {
			m.currentModel = m.client.ModelForSession(context.Background(), m.sessionID)
			m.orchestrator.Enabled = false
			m.currentModelProfile = screen.profile
		}
	}
	if screen.profile != "" && screen.reconnectID != "" {
		m.addSystemEntry(screen.message + " · Retry the paused model request to continue.")
	} else if screen.message != "" {
		m.addSystemEntry(screen.message)
	}
	m.updateLayout()
	return true, nil
}

var _ tea.Model = (*connectionScreen)(nil)

func (m *tuiModel) reconnectChatGPTForRecovery() (tea.Model, tea.Cmd) {
	screen := newConnectionScreen(m.modelConnections, false)
	screen.reconnectID = m.activeRecovery.ReconnectAccountID
	m.connectionScreen = screen
	return m, screen.Init()
}
