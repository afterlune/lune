package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

var themeModes = []ThemeMode{ThemeModeAuto, ThemeModeDark, ThemeModeLight}

type ActiveThemePicker struct {
	Selected int
	Original ThemeMode
}

func themeModeDescription(mode ThemeMode) string {
	switch mode {
	case ThemeModeAuto:
		return "Follow terminal appearance"
	case ThemeModeDark:
		return "Dark surface palette"
	case ThemeModeLight:
		return "Light surface palette"
	default:
		return ""
	}
}

func (m *tuiModel) openThemePicker() {
	original := CurrentThemeMode()
	selected := 0
	for i, mode := range themeModes {
		if mode == original {
			selected = i
			break
		}
	}
	m.modals.open()
	m.modals.theme = &ActiveThemePicker{Selected: selected, Original: original}
	m.input.autocompleteOpen = false
	m.updateLayout()
}

func (m *tuiModel) previewThemeMode(mode ThemeMode) {
	SetThemeMode(mode)
	m.applyThemeStyles()
	m.refreshViewportContent()
	m.updateLayout()
}

func (m *tuiModel) cancelThemePicker() {
	if m.modals.theme == nil {
		return
	}
	original := m.modals.theme.Original
	m.modals.theme = nil
	if original != "" && CurrentThemeMode() != original {
		m.previewThemeMode(original)
		return
	}
	m.updateLayout()
}

func (m *tuiModel) applyThemeMode(mode ThemeMode) {
	if mode != ThemeModeAuto && mode != ThemeModeDark && mode != ThemeModeLight {
		m.addSystemEntry(fmt.Sprintf("Unknown theme mode %q. Options: `auto`, `dark`, `light`.", mode))
		return
	}
	SetThemeMode(mode)
	m.applyThemeStyles()
	m.refreshViewportContent()
	m.updateLayout()
	if m.settingsStore == nil {
		m.addSystemEntry(fmt.Sprintf("Theme · `%s` (this run only)", mode))
		return
	}
	if err := m.settingsStore.SaveTUITheme(string(mode)); err != nil {
		m.addSystemEntry(fmt.Sprintf("Theme · `%s` for this run · Save failed: %v", mode, err))
		return
	}
	m.addSystemEntry(fmt.Sprintf("Theme · `%s` (active: %s)", mode, CurrentThemeMode()))
}

func (m *tuiModel) handleThemePickerKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.theme
	if p == nil {
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.cancelThemePicker()
		return m, nil
	case "left", "h", "up", "k":
		if p.Selected > 0 {
			p.Selected--
			m.previewThemeMode(themeModes[p.Selected])
		}
		return m, nil
	case "right", "l", "down", "j":
		if p.Selected < len(themeModes)-1 {
			p.Selected++
			m.previewThemeMode(themeModes[p.Selected])
		}
		return m, nil
	case "1", "2", "3":
		idx := int(keyStr[0] - '1')
		if idx >= 0 && idx < len(themeModes) {
			m.modals.theme = nil
			m.applyThemeMode(themeModes[idx])
		}
		return m, nil
	case "enter":
		selected := p.Selected
		m.modals.theme = nil
		m.applyThemeMode(themeModes[selected])
		return m, nil
	default:
		return m, nil
	}
}
