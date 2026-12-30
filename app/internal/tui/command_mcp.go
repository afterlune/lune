package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/mcp"
)

type mcpAuthDoneMsg struct {
	generation uint64
	name       string
	err        error
}

type ActiveMCPServerPicker struct {
	Action   string
	Names    []string
	Servers  []mcp.ServerStatus
	Selected int
	Notice   string
}

func (m *tuiModel) openMCPManager() (tea.Model, tea.Cmd) {
	if m.mcp == nil {
		m.addSystemEntry("MCP management is unavailable.")
		return m, nil
	}
	servers := m.mcp.MCPServers()
	if len(servers) == 0 {
		m.addSystemEntry("No MCP servers configured in `extensions.mcp` (config.json).")
		return m, nil
	}
	m.modals.open()
	m.modals.mcp.picker = &ActiveMCPServerPicker{Servers: servers}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) openMCPServerPicker(action string) (tea.Model, tea.Cmd) {
	if m.mcp == nil {
		m.addSystemEntry("MCP management is unavailable.")
		return m, nil
	}
	servers := m.mcp.MCPServers()
	var filtered []mcp.ServerStatus
	var names []string
	for _, server := range servers {
		if action == "enable" && server.Enabled {
			continue
		}
		if action == "disable" && !server.Enabled {
			continue
		}
		filtered = append(filtered, server)
		names = append(names, server.Name)
	}
	if len(names) == 0 {
		m.addSystemEntry(fmt.Sprintf("No MCP servers are available to %s.", action))
		return m, nil
	}
	m.modals.open()
	m.modals.mcp.picker = &ActiveMCPServerPicker{Action: action, Names: names, Servers: filtered}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (p *ActiveMCPServerPicker) itemCount() int {
	if len(p.Servers) > 0 {
		return len(p.Servers)
	}
	return len(p.Names)
}

func (p *ActiveMCPServerPicker) selectedName() string {
	if p.Selected < 0 {
		return ""
	}
	if p.Selected < len(p.Servers) {
		return p.Servers[p.Selected].Name
	}
	if p.Selected < len(p.Names) {
		return p.Names[p.Selected]
	}
	return ""
}

func (m *tuiModel) refreshMCPManager(p *ActiveMCPServerPicker) {
	if m.mcp == nil || p == nil {
		return
	}
	p.Servers = m.mcp.MCPServers()
	if len(p.Servers) == 0 {
		m.modals.mcp.picker = nil
		return
	}
	p.Selected = clamp(p.Selected, 0, len(p.Servers)-1)
}

func (m *tuiModel) handleMCPServerPickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.mcp.picker
	if p == nil {
		return m, nil
	}
	count := p.itemCount()
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.mcp.picker = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		if count > 0 {
			p.Selected = (p.Selected - 1 + count) % count
			p.Notice = ""
		}
		m.updateLayout()
		return m, nil
	case "down", "j":
		if count > 0 {
			p.Selected = (p.Selected + 1) % count
			p.Notice = ""
		}
		m.updateLayout()
		return m, nil
	case "r":
		if p.Action == "" {
			m.refreshMCPManager(p)
			p.Notice = "Refreshed server status"
			m.updateLayout()
		}
		return m, nil
	case "a":
		if p.Action != "" || count == 0 {
			return m, nil
		}
		if m.taskBusy() {
			p.Notice = "Cannot authorize an MCP server while a task is running."
			m.updateLayout()
			return m, nil
		}
		name := p.selectedName()
		m.modals.mcp.picker = nil
		return m, m.startMCPAuthentication(name)
	case "space", " ", "enter":
		if count == 0 {
			return m, nil
		}
		if p.Action != "" {
			if keyStr != "enter" {
				return m, nil
			}
			name := p.selectedName()
			action := p.Action
			m.modals.mcp.picker = nil
			return m.handleMCPCommand([]string{"/mcp", action, name})
		}
		if m.taskBusy() {
			p.Notice = "Cannot change MCP servers while a task is running."
			m.updateLayout()
			return m, nil
		}
		server := p.Servers[p.Selected]
		var err error
		if server.Enabled {
			err = m.mcp.DisableMCPServer(server.Name)
			if err == nil {
				p.Notice = fmt.Sprintf("Disabled %s", server.Name)
			} else {
				p.Notice = fmt.Sprintf("Failed to disable %s: %v", server.Name, err)
			}
		} else {
			err = m.mcp.EnableMCPServer(server.Name)
			if err == nil {
				p.Notice = fmt.Sprintf("Enabled %s", server.Name)
			} else {
				p.Notice = fmt.Sprintf("Failed to enable %s: %v", server.Name, err)
			}
		}
		m.refreshMCPManager(p)
		m.updateLayout()
		return m, nil
	default:
		return m, nil
	}
}

func (m *tuiModel) startMCPAuthentication(name string) tea.Cmd {
	if m.modals.mcp.authCancel != nil {
		m.addSystemEntry("Authorizing MCP · Esc cancel")
		return nil
	}
	if m.modals.mcp.authRunner == nil {
		if m.mcp == nil {
			m.addSystemEntry("MCP management is unavailable.")
			return nil
		}
		m.modals.mcp.authRunner = m.mcp.AuthenticateMCPServer
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.modals.mcp.authGeneration++
	generation := m.modals.mcp.authGeneration
	m.modals.mcp.authName = name
	m.modals.mcp.authCancel = cancel
	m.updateLayout()
	runner := m.modals.mcp.authRunner
	return func() tea.Msg {
		return mcpAuthDoneMsg{generation: generation, name: name, err: runner(ctx, name)}
	}
}

func (m *tuiModel) cancelMCPAuthentication(report bool) {
	if m.modals.mcp.authCancel == nil {
		return
	}
	name := m.modals.mcp.authName
	m.modals.mcp.authGeneration++
	m.modals.mcp.authCancel()
	m.modals.mcp.authCancel = nil
	m.modals.mcp.authName = ""
	if report {
		m.addSystemEntry(fmt.Sprintf("MCP · `%s` authorization cancelled", name))
	}
	m.updateLayout()
}

// handleMCPCommand handles the /mcp command.
func (m *tuiModel) handleMCPCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.mcp == nil {
		m.addSystemEntry("MCP management is unavailable.")
		return m, nil
	}
	if len(parts) == 1 {
		return m.openMCPManager()
	}
	subcommand := strings.ToLower(parts[1])
	switch subcommand {
	case "list":
		servers := m.mcp.MCPServers()
		if len(servers) == 0 {
			m.addSystemEntry("No MCP servers configured in `extensions.mcp` (config.json).")
			return m, nil
		}
		var lines []string
		lines = append(lines, "**Configured MCP Servers:**")
		for _, s := range servers {
			status := "Disabled"
			if s.Enabled {
				status = "Enabled"
			}
			conn := "Disconnected"
			if s.Connected {
				conn = "Connected"
			}
			endpoint := s.Endpoint
			if endpoint == "" {
				endpoint = s.Command
			}
			errStr := ""
			if s.LastError != "" {
				errStr = fmt.Sprintf(" · *Error: %s*", s.LastError)
			}
			if s.OverrideImplementation == "builtin" {
				errStr += " · Using built-in tools"
				if s.Retrying {
					errStr += " while retrying MCP"
				}
			} else if s.OverrideImplementation == "mcp" {
				errStr += " · MCP tool overrides active"
			}
			lines = append(lines, fmt.Sprintf("- **`%s`** (`%s`): %s, %s (%d tools)%s\n  Target: `%s`",
				s.Name, s.Transport, status, conn, s.ToolCount, errStr, endpoint))
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
	case "enable":
		if m.taskBusy() {
			m.addSystemEntry("Cannot change MCP servers while a task is running.")
			return m, nil
		}
		if len(parts) < 3 {
			return m.openMCPServerPicker("enable")
		}
		name := parts[2]
		if err := m.mcp.EnableMCPServer(name); err != nil {
			m.addSystemEntry(fmt.Sprintf("Failed to enable MCP server `%s`: %v", name, err))
		} else {
			m.addSystemEntry(fmt.Sprintf("MCP · `%s` enabled", name))
		}
	case "disable":
		if m.taskBusy() {
			m.addSystemEntry("Cannot change MCP servers while a task is running.")
			return m, nil
		}
		if len(parts) < 3 {
			return m.openMCPServerPicker("disable")
		}
		name := parts[2]
		if err := m.mcp.DisableMCPServer(name); err != nil {
			m.addSystemEntry(fmt.Sprintf("Failed to disable MCP server `%s`: %v", name, err))
		} else {
			m.addSystemEntry(fmt.Sprintf("MCP · `%s` disabled", name))
		}
	case "auth":
		if m.taskBusy() {
			m.addSystemEntry("Cannot authorize an MCP server while a task is running.")
			return m, nil
		}
		if len(parts) < 3 {
			return m.openMCPServerPicker("auth")
		}
		name := parts[2]
		return m, m.startMCPAuthentication(name)
	default:
		m.addSystemEntry(fmt.Sprintf("Unknown MCP subcommand `%s`. Usage: `/mcp [list|enable|disable|auth]`", subcommand))
	}
	return m, nil
}
