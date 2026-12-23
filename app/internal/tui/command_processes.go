package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
)

type processPickerMode string

const (
	processPickerStop processPickerMode = "stop"
	processPickerLogs processPickerMode = "logs"
)

func (m *tuiModel) openProcessPicker(mode processPickerMode) (tea.Model, tea.Cmd) {
	if m.commands == nil || m.sessionID == "" {
		m.addSystemEntry("Background process management unavailable (no active session runtime).")
		return m, nil
	}
	commands, err := m.commands.ListCommands(context.Background(), m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list background processes: " + err.Error())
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
			m.addSystemEntry("No background processes")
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
			return m.handleStopCommand([]string{"/stop", item.ID})
		}
		return m.handleLogsCommand([]string{"/logs", item.ID})
	default:
		return m, nil
	}
}

func (m *tuiModel) handlePsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.runtime == nil || m.commands == nil {
		m.addSystemEntry("Background process management unavailable (no active session runtime).")
		return m, nil
	}

	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list background processes: " + err.Error())
		return m, nil
	}

	if len(commands) == 0 {
		m.addSystemEntry("No background processes")
		return m, nil
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("**Background Processes (%d):**", len(commands)))
	for _, cmd := range commands {
		shortID := cmd.ID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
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
	lines = append(lines, "\n*Use `/stop <id|all>` to terminate, `/logs <id>` to inspect output.*")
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

	target := strings.ToLower(parts[1])
	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list processes: " + err.Error())
		return m, nil
	}

	if target == "all" {
		var active []core.CommandInfo
		for _, cmd := range commands {
			if cmd.Status.Active() {
				active = append(active, cmd)
			}
		}
		if len(active) == 0 {
			m.addSystemEntry("No active processes")
			return m, nil
		}
		var stopped []string
		var failed []string
		for _, cmd := range active {
			shortID := cmd.ID
			if len(shortID) > 8 {
				shortID = shortID[:8]
			}
			if _, err := m.commands.StopCommand(ctx, m.sessionID, cmd.ID); err != nil {
				failed = append(failed, shortID+": "+err.Error())
				continue
			}
			stopped = append(stopped, shortID)
		}
		lines := []string{fmt.Sprintf("Stopped %d of %d active background process(es): %s", len(stopped), len(active), strings.Join(stopped, ", "))}
		for _, failure := range failed {
			lines = append(lines, "Failed to stop process ["+failure+"]")
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
		return m, nil
	}

	var matches []core.CommandInfo
	for _, cmd := range commands {
		if strings.HasPrefix(strings.ToLower(cmd.ID), target) {
			matches = append(matches, cmd)
		}
	}

	if len(matches) == 0 {
		m.addSystemEntry(fmt.Sprintf("Process %q not found.", target))
		return m, nil
	}

	if len(matches) > 1 {
		var ids []string
		for _, match := range matches {
			s := match.ID
			if len(s) > 8 {
				s = s[:8]
			}
			ids = append(ids, s)
		}
		m.addSystemEntry(fmt.Sprintf("Process ID prefix %q is ambiguous (%d matches: %s).", target, len(matches), strings.Join(ids, ", ")))
		return m, nil
	}

	match := matches[0]
	if _, err := m.commands.StopCommand(ctx, m.sessionID, match.ID); err != nil {
		m.addSystemEntry("Failed to stop process: " + err.Error())
		return m, nil
	}

	shortID := match.ID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	m.addSystemEntry(fmt.Sprintf("Stopped background process `[%s]`: `%s`", shortID, match.Command))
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

	target := strings.ToLower(parts[1])
	tailLines := 50
	for i := 2; i < len(parts); i++ {
		if (parts[i] == "--tail" || parts[i] == "-n") && i+1 < len(parts) {
			if n, err := strconv.Atoi(parts[i+1]); err == nil && n > 0 {
				tailLines = n
				i++
			}
		}
	}

	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry("Failed to list processes: " + err.Error())
		return m, nil
	}

	var matches []core.CommandInfo
	for _, cmd := range commands {
		if strings.HasPrefix(strings.ToLower(cmd.ID), target) {
			matches = append(matches, cmd)
		}
	}

	if len(matches) == 0 {
		m.addSystemEntry(fmt.Sprintf("Process %q not found.", target))
		return m, nil
	}

	if len(matches) > 1 {
		var ids []string
		for _, match := range matches {
			s := match.ID
			if len(s) > 8 {
				s = s[:8]
			}
			ids = append(ids, s)
		}
		m.addSystemEntry(fmt.Sprintf("Process ID prefix %q is ambiguous (%d matches: %s).", target, len(matches), strings.Join(ids, ", ")))
		return m, nil
	}

	match := matches[0]
	out, err := m.commands.ReadCommand(ctx, m.sessionID, match.ID, core.CommandReadOptions{})
	if err != nil {
		m.addSystemEntry("Failed to read process output: " + err.Error())
		return m, nil
	}

	shortID := match.ID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}

	content := strings.TrimSpace(out.Output)
	if content == "" {
		m.addSystemEntry(fmt.Sprintf("Process `[%s]` (`%s`) produced no output yet.", shortID, match.Command))
		return m, nil
	}

	rawLines := strings.Split(content, "\n")
	totalLines := len(rawLines)
	if len(rawLines) > tailLines {
		rawLines = rawLines[len(rawLines)-tailLines:]
	}

	header := fmt.Sprintf("**Logs for `[%s]` (`%s`, %s):**", shortID, match.Command, match.Status)
	if totalLines > tailLines {
		header += fmt.Sprintf(" *(showing last %d of %d lines)*", tailLines, totalLines)
	}

	logBlock := "```\n" + strings.Join(rawLines, "\n") + "\n```"
	m.addSystemEntry(header + "\n" + logBlock)
	return m, nil
}
