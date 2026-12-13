package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/internal/slashcmd"
)

type ActivePermissionPicker struct {
	Selected int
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
		m.addSystemEntry("No model profiles are configured.")
		return m, nil
	}
	m.modals.open()
	m.modals.model = newModelPicker(profiles, m.activeProfile())
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) openPermissionPicker() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Permission management is unavailable.")
		return m, nil
	}
	// Fall back to auto, not to the first entry: a mode this build does not know
	// must never be preselected as read-only, which would silently downgrade the
	// user's permissions on Enter.
	selected := indexOfPermissionMode(core.PermissionAuto)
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
	m.modals.permission = &ActivePermissionPicker{Selected: selected}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleProfilePickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	if p := m.modals.model; p != nil {
		profile, cancel := p.key(keyStr, m.modelVisibleRows())
		if cancel || profile != "" {
			m.modals.model = nil
		}
		m.updateLayout()
		if profile != "" {
			if !m.profileExists(profile) {
				m.addSystemEntry("Model no longer available. Reopen /model to select another.")
				return m, nil
			}
			return m.handleModelCommand([]string{"/model", profile})
		}
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.model = nil
		m.modals.permission = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		if m.modals.permission != nil {
			m.modals.permission.Selected = (m.modals.permission.Selected - 1 + len(permissionModes)) % len(permissionModes)
		}
		m.updateLayout()
		return m, nil
	case "down", "j":
		if m.modals.permission != nil {
			m.modals.permission.Selected = (m.modals.permission.Selected + 1) % len(permissionModes)
		}
		m.updateLayout()
		return m, nil
	case "enter":
		if m.modals.permission != nil {
			selected := m.modals.permission.Selected
			if selected < 0 || selected >= len(permissionModes) {
				return m, nil
			}
			mode := permissionModes[selected]
			m.modals.permission = nil
			if err := m.client.SetPermissionMode(mode); err != nil {
				m.addSystemEntry("Failed to set permission mode: " + err.Error())
			} else {
				m.permissionMode = mode
				m.addSystemEntry(fmt.Sprintf("Permission mode set to `%s`.", mode))
			}
			m.updateLayout()
			return m, nil
		}
	}
	return m, nil
}
