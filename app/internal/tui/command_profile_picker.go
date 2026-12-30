package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/slashcmd"
)

type ActivePermissionPicker struct {
	Selected, Other int
	Plan            bool
}

// permissionModes comes from the shared slash-command registry: the picker index
// and the accepted command arguments must never diverge.
var permissionModes = slashcmd.PermissionModes()

// indexOfPermissionMode returns the picker index of a mode, or -1 when unknown.
func indexOfPermissionMode(mode core.PermissionMode) int {
	for i, candidate := range permissionModes {
		if candidate == mode {
			return i
		}
	}
	return -1
}

func (m *tuiModel) openModelPicker() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Model switching is unavailable.")
		return m, nil
	}
	profiles := m.client.ListModelProfiles()
	if len(profiles) == 0 {
		m.addSystemEntry("No model profiles")
		return m, nil
	}
	m.modals.open()
	var defaults core.ContextDefaults
	if m.client != nil {
		defaults = m.client.ProjectContextDefaults()
	}
	m.modals.model = newModelPickerWithBudget(profiles, m.activeProfile(), m.currentSessionBudgetSettings(), defaults)
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) openPermissionPicker() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Permission management is unavailable.")
		return m, nil
	}
	// Fall back to workspace, not to the first entry: a mode this build does not
	// know must never be preselected as read-only, which would silently downgrade
	// the user's permissions on Enter.
	selected := indexOfPermissionMode(core.PermissionWorkspace)
	if selected < 0 {
		selected = 0
	}
	for i, mode := range permissionModes {
		if mode == m.permissionMode {
			selected = i
			break
		}
	}
	m.modals.open()
	other := indexOfPermissionMode(m.planPermission)
	if other < 0 {
		other = indexOfPermissionMode(core.PermissionWorkspace)
	}
	if m.planMode {
		selected, other = other, selected
	}
	m.modals.permission = &ActivePermissionPicker{Selected: selected, Other: other, Plan: m.planMode}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleProfilePickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	if p := m.modals.model; p != nil {
		profile, cancel := p.key(keyStr, m.modelVisibleRows())
		var budget core.SessionSettings
		hasBudget := p.withBudget
		if hasBudget {
			budget = p.budgetSettings()
		}
		if cancel || profile != "" {
			m.modals.model = nil
		}
		m.updateLayout()
		if profile != "" {
			if !m.profileExists(profile) {
				m.addSystemEntry("Model no longer available. Reopen /model to select another.")
				return m, nil
			}
			if hasBudget {
				return m.applyModelChoiceWithBudget(profile, budget)
			}
			return m.handleModelCommand([]string{"/model", profile})
		}
		return m, nil
	}
	if m.modals.permission == nil {
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.model = nil
		m.modals.permission = nil
		m.updateLayout()
		return m, nil
	case "up", "down", "j", "k", "tab":
		p := m.modals.permission
		p.Plan = !p.Plan
		p.Selected, p.Other = p.Other, p.Selected
	case "left", "h":
		p := m.modals.permission
		p.Selected = max(0, p.Selected-1)
	case "right", "l":
		p := m.modals.permission
		p.Selected = min(len(permissionModes)-1, p.Selected+1)
	case "1", "2", "3":
		idx := int(keyStr[0] - '1')
		if idx >= 0 && idx < len(permissionModes) {
			m.modals.permission.Selected = idx
		}
	case "enter":
		p := m.modals.permission
		normal, plan := permissionModes[p.Selected], permissionModes[p.Other]
		if p.Plan {
			normal, plan = plan, normal
		}
		m.modals.permission = nil
		m.savePermissionPair(normal, plan, normal != m.permissionMode || !p.Plan, plan != m.planPermission || p.Plan)
	}
	m.updateLayout()
	return m, nil
}
