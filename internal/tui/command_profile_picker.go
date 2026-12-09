package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/internal/modelauth"
	"github.com/afterlune/lune/internal/slashcmd"
)

type ActiveModelPicker struct {
	Items    []core.ModelOption
	Selected int
}

type modelCatalogResult struct {
	picker   *ActiveModelPicker
	accounts []modelauth.Account
	err      error
}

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
	picker := &ActiveModelPicker{Items: profiles}
	for i, profile := range profiles {
		if strings.EqualFold(profile.Model, m.currentModel) {
			picker.Selected = i
			break
		}
	}
	for i, profile := range profiles {
		if strings.EqualFold(profile.Profile, m.currentModelProfile) {
			picker.Selected = i
			break
		}
	}
	m.modals.model = picker
	m.input.autocompleteOpen = false
	m.updateLayout()
	if m.modelConnections.Manager == nil {
		return m, nil
	}
	manager := m.modelConnections.Manager
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		accounts, err := manager.Accounts(ctx)
		return modelCatalogResult{picker: picker, accounts: accounts, err: err}
	}
}

func (m *tuiModel) applyModelCatalog(result modelCatalogResult) {
	if result.err != nil || m.modals.model != result.picker || len(result.accounts) == 0 {
		return
	}
	selectedProfile := ""
	if result.picker.Selected >= 0 && result.picker.Selected < len(result.picker.Items) {
		selectedProfile = result.picker.Items[result.picker.Selected].Profile
	}
	result.picker.Items = orderModelProfiles(result.picker.Items, result.accounts)
	for index, profile := range result.picker.Items {
		if profile.Profile == selectedProfile {
			result.picker.Selected = index
			return
		}
	}
}

func orderModelProfiles(profiles []core.ModelOption, accounts []modelauth.Account) []core.ModelOption {
	byProfile := make(map[string]core.ModelOption, len(profiles))
	for _, profile := range profiles {
		byProfile[profile.Profile] = profile
	}
	ordered := make([]core.ModelOption, 0, len(profiles))
	added := make(map[string]struct{}, len(profiles))
	for _, account := range accounts {
		for _, model := range account.Models {
			profileID := account.ProfileID(model.ID)
			if _, found := added[profileID]; found {
				continue
			}
			profile, found := byProfile[profileID]
			if !found {
				continue
			}
			ordered = append(ordered, profile)
			added[profileID] = struct{}{}
		}
	}
	for _, profile := range profiles {
		if _, found := added[profile.Profile]; found {
			continue
		}
		ordered = append(ordered, profile)
	}
	return ordered
}

func modelPickerLabel(profile core.ModelOption) string {
	name := modelProfileLabel(profile)
	provider := profile.Provider
	alias := profile.Profile
	if prefix, account, found := strings.Cut(provider, ":"); found && account != "" {
		kind := modelauth.Kind(prefix)
		if kind == modelauth.ChatGPT && strings.HasPrefix(alias, provider+":") {
			label := chatGPTModelLabel(profile.Model, name)
			if strings.HasPrefix(name, "Signed out · ") {
				return "Signed out · " + label
			}
			return label
		}
		if kind == modelauth.OpenRouter && strings.HasPrefix(alias, provider+":") {
			provider = kind.Label()
			name = strings.TrimPrefix(name, modelauth.OpenRouter.Label()+" · ")
			if modelName, signedOut := strings.CutPrefix(name, "Signed out · "); signedOut {
				name, provider = modelName, provider+" (signed out)"
			}
			alias = ""
		}
	}
	parts := []string{name}
	for _, detail := range []string{provider, profile.Model, alias} {
		if detail != "" && !slices.ContainsFunc(parts, func(part string) bool { return strings.EqualFold(part, detail) }) {
			parts = append(parts, detail)
		}
	}
	return strings.Join(parts, " · ")
}

func chatGPTModelLabel(modelID, fallback string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(modelID)), "-")
	if len(parts) >= 3 && parts[0] == "gpt" {
		label := "GPT-" + parts[1]
		for _, part := range parts[2:] {
			if part == "" {
				continue
			}
			label += "-" + strings.ToUpper(part[:1]) + part[1:]
		}
		return label
	}
	if _, name, found := strings.Cut(fallback, " · "); found {
		return name
	}
	return fallback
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
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.model = nil
		m.modals.permission = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		if m.modals.model != nil {
			m.modals.model.Selected = (m.modals.model.Selected - 1 + len(m.modals.model.Items)) % len(m.modals.model.Items)
		} else if m.modals.permission != nil {
			m.modals.permission.Selected = (m.modals.permission.Selected - 1 + len(permissionModes)) % len(permissionModes)
		}
		m.updateLayout()
		return m, nil
	case "down", "j":
		if m.modals.model != nil {
			m.modals.model.Selected = (m.modals.model.Selected + 1) % len(m.modals.model.Items)
		} else if m.modals.permission != nil {
			m.modals.permission.Selected = (m.modals.permission.Selected + 1) % len(permissionModes)
		}
		m.updateLayout()
		return m, nil
	case "enter":
		if m.modals.model != nil {
			selected := m.modals.model.Selected
			if selected < 0 || selected >= len(m.modals.model.Items) {
				return m, nil
			}
			profile := m.modals.model.Items[selected].Profile
			m.modals.model = nil
			return m.handleModelCommand([]string{"/model", profile})
		}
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
