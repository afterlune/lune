package tui

import "github.com/afterlune/lune/app/internal/settings"

// applyLastSessionDefaults seeds an unbound draft with the model choices this
// workspace used last, so restarting the TUI does not silently reset the model
// or the reasoning effort.
func (m *tuiModel) applyLastSessionDefaults() {
	if m.settingsStore == nil || m.sessionID != "" {
		return
	}
	last, err := m.settingsStore.LastSessionSettings(m.workspace)
	if err != nil {
		m.addSystemEntry("Could not load workspace settings: " + err.Error())
		return
	}
	if m.client != nil {
		var notice string
		last, notice = settings.ResolveDraft(last, m.client.ListModelProfiles(), m.client.DefaultModelProfile())
		if notice != "" {
			m.addSystemEntry(notice)
		}
		if last.ModelProfile != "" {
			m.setProfile(last.ModelProfile)
		}
	}
	m.orchestrator = last.Orchestrator
	if (last.ReasoningEffort != "" || m.client != nil) && m.reasoningEffort == settings.DefaultReasoningEffort {
		m.reasoningEffort = last.ReasoningEffort
	}
	if last.FastProfile != "" && (last.FastProfile == m.currentModelProfile || m.client == nil) {
		m.fastMode = true
	}
	m.sessionContextWindow = cloneInt64Ptr(last.ContextWindow)
	m.sessionMaxOutputTokens = cloneInt64Ptr(last.MaxOutputTokens)
	m.sessionReserveOutput = cloneInt64Ptr(last.ReserveOutputTokens)
	m.sessionAutoCompact = cloneBoolPtr(last.AutoCompact)
	m.sessionAutoCompactThreshold = cloneFloat64Ptr(last.AutoCompactThreshold)
}

func (m *tuiModel) remember(change func(settings.WorkspaceDefaults) error) {
	if m.settingsStore == nil {
		return
	}
	prefs, err := m.settingsStore.WorkspaceDefaults(m.workspace, false)
	if err == nil {
		err = change(prefs)
	}
	if err != nil {
		m.addSystemEntry("Session updated, but could not remember workspace settings: " + err.Error())
	}
}

// profileExists reports whether the configured profiles still contain this
// choice, so a deleted provider falls back to the project default instead of
// failing the first task.
func (m *tuiModel) profileExists(profile string) bool {
	if profile == "" {
		return false
	}
	if m.client == nil {
		return false
	}
	for _, option := range m.client.ListModelProfiles() {
		if option.Profile == profile {
			return true
		}
	}
	return false
}
