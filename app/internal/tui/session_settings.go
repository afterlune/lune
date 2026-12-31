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

// selectModelAndBudget atomically applies a model profile and its context/output/compaction
// overrides to either the active session or the unbound draft, then remembers them.
func (m *tuiModel) selectModelAndBudget(profile string, contextWindow, maxOutputTokens *int64, autoCompact *bool, autoCompactThreshold *float64) error {
	budget := core.SessionSettings{
		ContextWindow:        cloneInt64Ptr(contextWindow),
		MaxOutputTokens:      cloneInt64Ptr(maxOutputTokens),
		ReserveOutputTokens:  cloneInt64Ptr(m.sessionReserveOutput),
		AutoCompact:          cloneBoolPtr(autoCompact),
		AutoCompactThreshold: cloneFloat64Ptr(autoCompactThreshold),
	}
	if m.sessionID != "" {
		saved, err := settings.ApplyModelAndBudget(context.Background(), m.client, m.sessionID, profile, contextWindow, maxOutputTokens, autoCompact, autoCompactThreshold)
		if err != nil {
			return err
		}
		if err := m.adoptSettings(saved); err != nil {
			return err
		}
		m.remember(func(p settings.WorkspaceDefaults) error { return p.RememberSession(saved) })
		return nil
	}
	m.orchestrator.Enabled = false
	m.setProfile(profile)
	m.setSessionBudgetFields(budget)
	m.refreshMainContextWindow()
	m.remember(func(p settings.WorkspaceDefaults) error { return p.SelectModelWithBudget(profile, budget) })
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
	m.recoveryMode = saved.Recovery
	m.setProfile(saved.ModelProfile)
	m.fastMode, m.reasoningEffort, m.orchestrator = saved.FastMode, saved.ReasoningEffort, roles
	m.setSessionBudgetFields(saved)
	m.refreshMainContextWindow()
	return nil
}
