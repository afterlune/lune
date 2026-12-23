package tui

import (
	"github.com/afterlune/lune/app/internal/settings"
)

// applyLastSessionDefaults seeds an unbound draft with the model choices this
// workspace used last, so restarting the TUI does not silently reset the model
// or the reasoning effort.
func (m *tuiModel) applyLastSessionDefaults() {
	if m.settingsStore == nil || m.sessionID != "" {
		return
	}
	last, err := m.settingsStore.LastSessionSettings(m.workspace)
	if err != nil {
		return
	}
	if m.pendingModelProfile == "" {
		m.orchestrator = last.Orchestrator
	}
	if m.pendingModelProfile == "" && m.client != nil && (m.profileExists(last.ModelProfile) || internalProfile(last.ModelProfile)) {
		m.pendingModelProfile = last.ModelProfile
		m.currentModelProfile = last.ModelProfile
	}
	if last.ReasoningEffort != "" && m.reasoningEffort == settings.DefaultReasoningEffort {
		m.reasoningEffort = last.ReasoningEffort
	}
	if last.FastMode && !m.fastMode {
		m.fastMode = true
	}
}

// saveLastSessionDefaults remembers the current choices for the next session.
// It runs on explicit changes only, so browsing an old session never rewrites
// the workspace default.
func (m *tuiModel) saveLastSessionDefaults() {
	if m.settingsStore == nil {
		return
	}
	profile := m.currentModelProfile
	if profile == "" {
		profile = m.pendingModelProfile
	}
	if err := m.settingsStore.SaveLastSessionSettings(m.workspace, settings.LastSessionSettings{
		ModelProfile: profile, Orchestrator: m.orchestrator,
		ReasoningEffort: m.reasoningEffort,
		FastMode:        m.fastMode,
	}); err != nil {
		m.addSystemEntry("Could not remember workspace settings: " + err.Error())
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
