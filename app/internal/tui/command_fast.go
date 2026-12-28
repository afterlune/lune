package tui

import (
	"errors"
	"github.com/afterlune/lune/app/extensions/subagent"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
)

func (m *tuiModel) supportsFastMode() bool {
	if m.client == nil || m.orchestrator.Enabled {
		return false
	}
	return m.client.ModelSupportsFastMode(m.currentModelProfile)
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
	if err := m.mutateSessionSettings(func(settings *core.SessionSettings) error {
		if settings.ModelProfile != m.currentModelProfile {
			return errors.New("model changed, reload the session before changing Fast")
		}
		roles, err := subagent.OrchestratorFromSession(*settings)
		if err != nil {
			return err
		}
		if roles.Enabled {
			return errors.New("Fast is unavailable in Orchestrator")
		}
		settings.FastMode = enable
		return nil
	}); err != nil {
		m.addSystemEntry("Failed to update Fast mode: " + err.Error())
		return m, nil
	}
	m.fastMode = enable
	m.remember(func(p settings.WorkspaceDefaults) error {
		return p.SetFast(m.currentModelProfile, m.client.DefaultModelProfile(), enable)
	})
	if enable {
		m.addSystemEntry("Fast on · New turns may cost more or use more quota")
	} else {
		m.addSystemEntry("Fast off · Applies to new turns")
	}
	m.updateLayout()
	return m, nil
}
