package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/logcmd"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type processPickerMode string

const (
	processPickerManage processPickerMode = "manage"
	processPickerStop   processPickerMode = "stop"
	processPickerLogs   processPickerMode = "logs"
)

func (m *tuiModel) processLogVisibleLines() int {
	if m.height <= 0 {
		return 10
	}
	lines := m.height - 12
	if lines > 18 {
		lines = 18
	}
	if lines < 5 {
		lines = 5
	}
	return lines
}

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
	m.modals.process = processModalState{
		open:  true,
		mode:  mode,
		items: items,
	}
	m.input.autocompleteOpen = false
	if mode == processPickerLogs && len(items) == 1 {
		m.modals.process.singleEntryLogs = true
		m.loadProcessLogsIntoModal(items[0], items)
	}
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) refreshProcessList(keepID string) bool {
	if m.commands == nil || m.sessionID == "" {
		return false
	}
	commands, err := m.commands.ListCommands(context.Background(), m.sessionID)
	if err != nil {
		m.modals.process.notice = "Failed to refresh: " + err.Error()
		return false
	}
	mode := m.modals.process.mode
	items := make([]core.CommandInfo, 0, len(commands))
	for _, command := range commands {
		if mode == processPickerStop && !command.Status.Active() {
			continue
		}
		items = append(items, command)
	}
	m.modals.process.items = items
	if len(items) == 0 {
		return false
	}
	selected := 0
	for i, item := range items {
		if item.ID == keepID {
			selected = i
			break
		}
	}
	m.modals.process.selected = clamp(selected, 0, len(items)-1)
	if m.modals.process.viewingLogs {
		for _, item := range items {
			if item.ID == m.modals.process.logCommand.ID {
				m.modals.process.logCommand = item
				break
			}
		}
	}
	return true
}

func (m *tuiModel) loadProcessLogsIntoModal(command core.CommandInfo, list []core.CommandInfo) {
	ctx := context.Background()
	labels := logcmd.DisplayIDs(list)
	displayID := labels[command.ID]
	if displayID == "" {
		displayID = command.ID
	}
	v, err := logcmd.Read([]string{command.ID}, list, func(id string, opts core.CommandReadOptions) (core.CommandOutput, error) {
		return m.commands.ReadCommand(ctx, m.sessionID, id, opts)
	})
	p := &m.modals.process
	p.viewingLogs = true
	p.logCommand = command
	p.logDisplayID = displayID
	p.logScroll = 0
	if err != nil {
		p.logRaw = ""
		p.logLines = nil
		p.logNote = "Failed to read logs: " + err.Error()
		return
	}
	p.logRaw = v.Text
	p.logNote = v.Note
	trimmed := strings.TrimRight(v.Text, "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		p.logLines = nil
	} else {
		p.logLines = strings.Split(trimmed, "\n")
	}
	// Start scrolled to the latest output.
	visible := m.processLogVisibleLines()
	p.logScroll = max(0, len(p.logLines)-visible)
}

func (m *tuiModel) stopProcessFromModal(id string, all bool) {
	if m.commands == nil || m.sessionID == "" {
		m.modals.process.notice = "Process termination unavailable."
		return
	}
	ctx := context.Background()
	commands, err := m.commands.ListCommands(ctx, m.sessionID)
	if err != nil {
		m.modals.process.notice = "Failed to list processes: " + err.Error()
		return
	}
	target := id
	if all {
		target = "all"
	}
	result, err := logcmd.Stop(target, commands, func(stopID string) (core.CommandOutput, error) {
		return m.commands.StopCommand(ctx, m.sessionID, stopID)
	})
	notice := ""
	if err != nil {
		notice = err.Error()
	} else {
		notice = strings.Join(append([]string{result.Summary()}, result.Failures...), " · ")
	}
	if !m.refreshProcessList(id) && m.modals.process.mode == processPickerStop && !m.modals.process.viewingLogs {
		m.modals.process = processModalState{}
		m.addSystemEntry(notice)
		return
	}
	m.modals.process.notice = notice
}

func (m *tuiModel) handleProcessPickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := &m.modals.process
	if !p.open {
		return m, nil
	}
	if p.viewingLogs {
		visible := m.processLogVisibleLines()
		maxScroll := max(0, len(p.logLines)-visible)
		switch keyStr {
		case "q":
			*p = processModalState{}
			m.updateLayout()
			return m, nil
		case "esc", "left", "backspace":
			if p.singleEntryLogs || keyStr == "q" {
				*p = processModalState{}
			} else {
				p.viewingLogs = false
				p.notice = ""
			}
			m.updateLayout()
			return m, nil
		case "up", "k":
			p.logScroll = max(0, p.logScroll-1)
		case "down", "j":
			p.logScroll = min(maxScroll, p.logScroll+1)
		case "pgup":
			p.logScroll = max(0, p.logScroll-visible)
		case "pgdown":
			p.logScroll = min(maxScroll, p.logScroll+visible)
		case "home", "g":
			p.logScroll = 0
		case "end", "G":
			p.logScroll = maxScroll
		case "r":
			prevScroll := p.logScroll
			m.refreshProcessList(p.logCommand.ID)
			m.loadProcessLogsIntoModal(p.logCommand, p.items)
			newMax := max(0, len(p.logLines)-visible)
			p.logScroll = clamp(prevScroll, 0, newMax)
			p.notice = "Logs refreshed"
		case "x", "s":
			if p.logCommand.Status.Active() {
				m.stopProcessFromModal(p.logCommand.ID, false)
				m.loadProcessLogsIntoModal(p.logCommand, p.items)
			} else {
				p.notice = "Process is no longer active"
			}
		case "c":
			cmd := m.copyTextToClipboardAs(p.logRaw, func(count int) string {
				return fmt.Sprintf("Copied %d chars of logs to clipboard", count)
			})
			m.updateLayout()
			return m, cmd
		}
		m.updateLayout()
		return m, nil
	}

	switch keyStr {
	case "esc", "q":
		*p = processModalState{}
		m.updateLayout()
		return m, nil
	case "up", "k":
		if len(p.items) > 0 {
			p.selected = (p.selected - 1 + len(p.items)) % len(p.items)
			p.notice = ""
		}
		m.updateLayout()
		return m, nil
	case "down", "j":
		if len(p.items) > 0 {
			p.selected = (p.selected + 1) % len(p.items)
			p.notice = ""
		}
		m.updateLayout()
		return m, nil
	case "r":
		keepID := ""
		if p.selected >= 0 && p.selected < len(p.items) {
			keepID = p.items[p.selected].ID
		}
		if m.refreshProcessList(keepID) {
			p.notice = "Refreshed"
		}
		m.updateLayout()
		return m, nil
	case "x", "s":
		if p.selected >= 0 && p.selected < len(p.items) {
			item := p.items[p.selected]
			if item.Status.Active() {
				m.stopProcessFromModal(item.ID, false)
			} else {
				p.notice = "Process is no longer active"
			}
			m.updateLayout()
		}
		return m, nil
	case "X":
		m.stopProcessFromModal("", true)
		m.updateLayout()
		return m, nil
	case "enter", "l", "right":
		if p.selected < 0 || p.selected >= len(p.items) {
			return m, nil
		}
		item := p.items[p.selected]
		if p.mode == processPickerStop && keyStr == "enter" {
			m.stopProcessFromModal(item.ID, false)
			m.updateLayout()
			return m, nil
		}
		m.loadProcessLogsIntoModal(item, p.items)
		m.updateLayout()
		return m, nil
	default:
		return m, nil
	}
}

func (m *tuiModel) handlePsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.runtime == nil || m.commands == nil {
		m.addSystemEntry("Command management unavailable (no active session runtime).")
		return m, nil
	}
	return m.openProcessPicker(processPickerManage)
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
