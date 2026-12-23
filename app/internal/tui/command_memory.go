package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/afterlune/lune/app/internal/engram"
)

func (m *tuiModel) handleMemoryCommand(parts []string) (tea.Model, tea.Cmd) {
	message := engram.StatusMessage(nil)
	if m.mcp != nil {
		message = engram.StatusMessage(m.mcp.MCPServers())
	}
	m.addSystemEntry(message)
	m.updateLayout()
	return m, nil
}
