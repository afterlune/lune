package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/charmbracelet/x/ansi"
)

var recoveryModes = [...]struct{ name, description string }{
	{"inherit", ""},
	{"off", "Only short retries"},
	{"safe", "Stop if a request might have been billed"},
	{"auto", "Stop after 3 uncertain requests per step"},
	{"persistent", "Keep retrying · may repeat charges"},
}

type recoveryPicker struct {
	selected int
	// A task override belongs only to the specific recovery card that opened it.
	task *ActiveRecovery
}

func (m *tuiModel) handleRecoveryCommand(parts []string) (tea.Model, tea.Cmd) {
	args := parts[1:]
	p := &recoveryPicker{}
	mode := m.recoveryMode
	if len(args) > 0 && strings.EqualFold(args[0], "task") {
		if m.activeRecovery == nil {
			m.addSystemEntry("No model request is waiting for recovery.")
			return m, nil
		}
		p.task = m.activeRecovery
		mode = p.task.Override
		args = args[1:]
	}
	if len(args) > 0 {
		mode = strings.ToLower(args[0])
	}
	if mode == "" {
		mode = "inherit"
	}
	for i, opt := range recoveryModes {
		if opt.name != mode || len(args) > 1 {
			continue
		}
		p.selected = i
		if len(args) > 0 {
			return m.applyRecoveryChoice(p)
		}
		m.modals.open()
		m.modals.recovery = p
		m.updateLayout()
		return m, nil
	}
	m.addSystemEntry("Usage: /recovery [task] [inherit|off|safe|auto|persistent]")
	return m, nil
}

func (m *tuiModel) applyRecoveryChoice(p *recoveryPicker) (tea.Model, tea.Cmd) {
	mode := recoveryModes[p.selected].name
	if mode == "inherit" {
		mode = ""
	}
	var message string
	switch {
	case p.task != nil:
		if p.task != m.activeRecovery {
			m.addSystemEntry("The pending request changed. No settings were applied.")
			m.updateLayout()
			return m, nil
		}
		p.task.Override = mode
		if mode == "" {
			mode = p.task.Mode
		}
		message = "Next manual retry · " + mode
	default:
		if err := m.mutateSessionSettings(func(s *core.SessionSettings) error { s.Recovery = mode; return nil }); err != nil {
			m.addSystemEntry(err.Error())
			m.updateLayout()
			return m, nil
		}
		m.recoveryMode = mode
		settings := core.SessionSettings{Recovery: mode}
		mode = m.client.RecoveryMode(settings)
		message = fmt.Sprintf("Recovery · %s (%s, next turn)", mode, m.client.RecoverySource(settings))
	}
	if mode == "persistent" {
		message += " · May incur repeated charges."
	}
	m.addSystemEntry(message)
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleRecoveryPickerKey(key string) (tea.Model, tea.Cmd) {
	p := m.modals.recovery
	switch key {
	case "esc", "ctrl+c", "q":
		m.modals.close()
	case "tab", "shift+tab":
		if p.task != nil {
			return m.handleRecoveryCommand([]string{"/recovery"})
		}
		if m.activeRecovery != nil {
			return m.handleRecoveryCommand([]string{"/recovery", "task"})
		}
	case "up", "k":
		p.selected = max(0, p.selected-1)
	case "down", "j":
		p.selected = min(len(recoveryModes)-1, p.selected+1)
	case "1", "2", "3", "4", "5":
		p.selected = int(key[0] - '1')
	case "enter":
		m.modals.close()
		return m.applyRecoveryChoice(p)
	default:
		return m, nil
	}
	m.updateLayout()
	return m, nil
}

func recoveryRow(i int, name string) string { return fmt.Sprintf("%d. %s", i+1, name) }

func (m *tuiModel) renderRecoveryPicker(width int) string {
	p := m.modals.recovery
	inner := max(1, width-4)
	scope := "Session · future turns"
	current := m.recoveryMode
	inherited := m.client.RecoveryMode(core.SessionSettings{}) + " · " + m.client.RecoverySource(core.SessionSettings{})
	if p.task != nil {
		scope = "Next manual retry"
		current = p.task.Override
		inherited = p.task.Mode + " · current task"
	}
	if current == "" {
		current = "inherit"
	}
	title := "Model recovery · " + scope
	lines := []string{styleTextPrimary().Bold(true).Render(ansi.Truncate(title, inner, "…"))}
	for i, opt := range recoveryModes {
		label := recoveryRow(i, opt.name)
		if current == opt.name {
			label += " ✓"
		}
		marker := "  "
		if i == p.selected {
			marker = "› "
		}
		desc := opt.description
		if i == 0 {
			desc = inherited
		}
		gap := strings.Repeat(" ", max(1, 19-len([]rune(label))))
		if inner < 62 {
			gap = ""
			desc = ""
		} else {
			desc = ansi.Truncate(desc, inner-21, "…")
		}
		lines = append(lines, renderQuestionOptionLine(marker, label, gap, desc, i == p.selected, inner))
	}
	if inner < 62 {
		desc := recoveryModes[p.selected].description
		if p.selected == 0 {
			desc = inherited
		}
		lines = append(lines, styleTextMuted().Render(ansi.Wrap(desc, inner, " ")))
	}
	hint := "↑↓ Select · Enter Save · Esc Cancel"
	if m.activeRecovery != nil {
		hint = "Tab Scope · " + hint
	}
	lines = append(lines, styleTextMuted().Render(ansi.Wrap(hint, inner, " ")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}
