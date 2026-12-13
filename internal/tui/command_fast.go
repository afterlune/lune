package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
)

func (m *tuiModel) supportsFastMode() bool {
	if m.client == nil || m.orchestrator.Enabled {
		return false
	}
	profile := m.currentModelProfile
	if m.sessionID == "" {
		profile = m.pendingModelProfile
	}
	return m.client.ModelSupportsFastMode(profile)
}

func (m *tuiModel) handleFastCommand(parts []string) (tea.Model, tea.Cmd) {
	if !m.supportsFastMode() {
		m.addSystemEntry("Fast mode is unavailable for the current model.")
		return m, nil
	}
	enable := !m.fastMode
	if len(parts) > 1 {
		switch {
		case len(parts) == 2 && strings.EqualFold(parts[1], "on"):
			enable = true
		case len(parts) == 2 && strings.EqualFold(parts[1], "off"):
			enable = false
		default:
			m.addSystemEntry("Usage: `/fast [on|off]`.")
			return m, nil
		}
	}
	if err := m.mutateSessionSettings(func(settings *core.SessionSettings) {
		settings.FastMode = enable
	}); err != nil {
		m.addSystemEntry("Failed to update Fast mode: " + err.Error())
		return m, nil
	}
	m.fastMode = enable
	m.saveLastSessionDefaults()
	if enable {
		m.addSystemEntry("Fast mode enabled for new turns. The provider may charge more or use more of your plan allowance.")
	} else {
		m.addSystemEntry("Fast mode disabled for new turns.")
	}
	m.updateLayout()
	return m, nil
}
