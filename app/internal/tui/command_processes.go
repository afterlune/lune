package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/logcmd"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type processPickerMode string

const (
	processPickerStop processPickerMode = "stop"
	processPickerLogs processPickerMode = "logs"
)

func (m *tuiModel) openProcessPicker(mode processPickerMode) (tea.Model, tea.Cmd) {
	if m.commands == nil || m.sessionID == "" {
		m.addSystemEntry("Command management unavailable (no active session runtime).")
		return m, nil
	}
	commands, err := m.commands.ListCommands(context.Background(), m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list session commands: " + err.Error())
		return m, nil
	}
	items := make([]core.CommandInfo, 0, len(commands))
	for _, command := range commands {
		if mode == processPickerStop && !command.Status.Active() {
			continue
		}
		items = append(items, command)
	}
	if len(items) == 0 {
		if mode == processPickerStop {
			m.addSystemEntry("No active processes")
		} else {
			m.addSystemEntry("No session commands")
		}
		return m, nil
	}
	m.modals.open()
	m.modals.process.open = true
	m.modals.process.mode = mode
	m.modals.process.items = items
	m.modals.process.selected = 0
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleProcessPickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	if !m.modals.process.open {
		return m, nil
	}
	switch keyStr {
	case "esc", "q":
		m.modals.process.open = false
		m.modals.process.items = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		if len(m.modals.process.items) > 0 {
			m.modals.process.selected = (m.modals.process.selected - 1 + len(m.modals.process.items)) % len(m.modals.process.items)
		}
		m.updateLayout()
		return m, nil
	case "down", "j":
		if len(m.modals.process.items) > 0 {
			m.modals.process.selected = (m.modals.process.selected + 1) % len(m.modals.process.items)
		}
		m.updateLayout()
		return m, nil
	case "enter":
		if m.modals.process.selected < 0 || m.modals.process.selected >= len(m.modals.process.items) {
			return m, nil
		}
		item := m.modals.process.items[m.modals.process.selected]
		mode := m.modals.process.mode
		m.modals.process.open = false
		m.modals.process.items = nil
		m.updateLayout()
		if mode == processPickerStop {
			return m.handleStopCommand([]string{"/stop-cmd", item.ID})
		}
		return m.handleLogsCommand([]string{"/logs", item.ID})
	default:
		return m, nil
	}
}

func (m *tuiModel) handlePsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.runtime == nil || m.commands == nil {
		m.addSystemEntry("Command management unavailable (no active session runtime).")
		return m, nil
	}

	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list session commands: " + err.Error())
		return m, nil
	}

	if len(commands) == 0 {
		m.addSystemEntry("No session commands")
		return m, nil
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("**Session Commands (%d):**", len(commands)))
	labels := logcmd.DisplayIDs(commands)
	for _, cmd := range commands {
		shortID := labels[cmd.ID]
		statusStr := string(cmd.Status)
		if cmd.Background {
			statusStr += " · session service"
		}
		timeInfo := ""
		if !cmd.FinishedAt.IsZero() {
			timeInfo = fmt.Sprintf(" *(duration %s)*", formatDuration(cmd.FinishedAt.Sub(cmd.StartedAt)))
		} else if !cmd.StartedAt.IsZero() {
			timeInfo = fmt.Sprintf(" *(started %s ago)*", formatDuration(time.Since(cmd.StartedAt)))
		}
		exitStr := ""
		if cmd.ExitCode != nil {
			exitStr = fmt.Sprintf(" `exit %d`", *cmd.ExitCode)
		}
		lines = append(lines, fmt.Sprintf("- `[%s]` **%s**%s · `%s`%s", shortID, statusStr, exitStr, cmd.Command, timeInfo))
	}
	lines = append(lines, "\n*Use `/stop-cmd <id|all>` to terminate, `/logs <id>` to inspect output.*")
	m.addSystemEntry(strings.Join(lines, "\n"))
	return m, nil
}

func (m *tuiModel) handleStopCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.runtime == nil || m.commands == nil {
		m.addSystemEntry("Process termination unavailable (no active session runtime).")
		return m, nil
	}

	if len(parts) < 2 {
		return m.openProcessPicker(processPickerStop)
	}

	if len(parts) != 2 {
		m.addSystemEntry("Usage: /stop-cmd [id|prefix|all]")
		return m, nil
	}
	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list processes: " + err.Error())
		return m, nil
	}
	result, err := logcmd.Stop(parts[1], commands, func(id string) (core.CommandOutput, error) { return m.commands.StopCommand(ctx, m.sessionID, id) })
	if err != nil {
		m.addSystemEntry(err.Error())
	} else {
		m.addSystemEntry(strings.Join(append([]string{result.Summary()}, result.Failures...), "\n"))
	}
	return m, nil
}

func (m *tuiModel) handleLogsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.runtime == nil || m.commands == nil {
		m.addSystemEntry("Process logs unavailable (no active session runtime).")
		return m, nil
	}

	if len(parts) < 2 {
		return m.openProcessPicker(processPickerLogs)
	}

	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list processes: " + err.Error())
		return m, nil
	}

	v, err := logcmd.Read(parts[1:], commands, func(id string, opts core.CommandReadOptions) (core.CommandOutput, error) {
		return m.commands.ReadCommand(ctx, m.sessionID, id, opts)
	})
	if err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	header := fmt.Sprintf("**Logs for `[%s]` (`%s`, %s)**", v.ID, terminaltext.Sanitize(v.Command.Command), v.Command.Status)
	if v.Text == "" {
		v.Text = "(no output)"
	}
	width := 3
	for line := range strings.SplitSeq(v.Text, "\n") {
		line = strings.TrimLeft(line, " ")
		width = max(width, len(line)-len(strings.TrimLeft(line, "`"))+1)
	}
	fence := strings.Repeat("`", width)
	m.addSystemEntry(header + "\n" + fence + "\n" + strings.TrimSuffix(v.Text, "\n") + "\n" + fence + "\n" + v.Note)
	return m, nil
}
