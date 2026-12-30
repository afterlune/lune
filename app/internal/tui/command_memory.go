package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/internal/engram"
)

type memoryModalState struct {
	server mcp.ServerStatus
	notice string
}

func (m *tuiModel) findEngramServer() (mcp.ServerStatus, bool) {
	if m.mcp == nil {
		return mcp.ServerStatus{}, false
	}
	for _, s := range m.mcp.MCPServers() {
		if s.Name == engram.ServerName {
			return s, true
		}
	}
	return mcp.ServerStatus{}, false
}

func (m *tuiModel) handleMemoryCommand(parts []string) (tea.Model, tea.Cmd) {
	if len(parts) == 1 {
		if server, ok := m.findEngramServer(); ok {
			m.modals.open()
			m.modals.memory = &memoryModalState{server: server}
			m.input.autocompleteOpen = false
			m.updateLayout()
			return m, nil
		}
	}
	message := engram.StatusMessage(nil)
	if m.mcp != nil {
		message = engram.StatusMessage(m.mcp.MCPServers())
	}
	m.addSystemEntry(message)
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleMemoryModalKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.memory
	if p == nil {
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.memory = nil
		m.updateLayout()
		return m, nil
	case "r":
		if server, ok := m.findEngramServer(); ok {
			p.server = server
			p.notice = "Refreshed"
		}
		m.updateLayout()
		return m, nil
	case "enter", " ", "space":
		if m.taskBusy() {
			p.notice = "Workspace memory changes are unavailable while a task is running."
			m.updateLayout()
			return m, nil
		}
		var err error
		if p.server.Enabled {
			err = m.mcp.DisableMCPServer(engram.ServerName)
			if err == nil {
				p.notice = "Disabled Engram memory"
			} else {
				p.notice = fmt.Sprintf("Failed to disable Engram: %v", err)
			}
		} else {
			err = m.mcp.EnableMCPServer(engram.ServerName)
			if err == nil {
				p.notice = "Enabled Engram memory"
			} else {
				p.notice = fmt.Sprintf("Failed to enable Engram: %v", err)
			}
		}
		if server, ok := m.findEngramServer(); ok {
			p.server = server
		}
		m.updateLayout()
		return m, nil
	default:
		return m, nil
	}
}
