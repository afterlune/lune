package tui

import (
	"context"
	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"

	"github.com/afterlune/lune/app/internal/settings"
)

// An unbound draft uses the same profile ID as the picker and the footer.
// A bound session must accept the change before we remember it.
func (m *tuiModel) selectModelProfile(profile string) error {
	if m.sessionID != "" {
		saved, err := settings.ApplyModelProfile(context.Background(), m.client, m.sessionID, profile)
		if err != nil {
			return err
		}
		if err := m.adoptSettings(saved); err != nil {
			return err
		}
	} else {
		m.orchestrator.Enabled = false
		m.setProfile(profile)
		m.refreshMainContextWindow()
	}
	m.remember(func(p settings.WorkspaceDefaults) error { return p.SelectModel(profile) })
	return nil
}

func (m *tuiModel) setProfile(profile string) {
	if m.currentModelProfile != profile {
		m.fastMode = false
	}
	m.currentModelProfile = profile
	m.currentModel = ""
	for _, option := range m.client.ListModelProfiles() {
		if option.Profile == profile {
			m.currentModel = option.Model
			break
		}
	}
}

func (m *tuiModel) adoptSettings(saved core.SessionSettings) error {
	roles, err := subagent.OrchestratorFromSession(saved)
	if err != nil {
		return err
	}
	m.setProfile(saved.ModelProfile)
	m.fastMode, m.reasoningEffort, m.orchestrator = saved.FastMode, saved.ReasoningEffort, roles
	m.refreshMainContextWindow()
	return nil
}
