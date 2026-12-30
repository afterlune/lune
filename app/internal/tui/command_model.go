package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/afterlune/lune/app/internal/slashcmd"
	"github.com/afterlune/lune/app/internal/toolchains"
)

// handlePlanCommand handles the /plan command.
func (m *tuiModel) handlePlanCommand(parts []string) (tea.Model, tea.Cmd) {
	if len(parts) != 1 {
		m.addSystemEntry("Usage: `/plan` to toggle Plan mode.")
		return m, nil
	}
	return m.togglePlanMode()
}

// togglePlanMode switches between normal and Plan mode without changing permissions.
func (m *tuiModel) togglePlanMode() (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Plan mode is unavailable without a Core client.")
		return m, nil
	}
	if m.runtime != nil {
		state, err := m.runtime.State(context.Background())
		if err != nil {
			m.addSystemEntry("Could not confirm the session task state; try switching Plan mode again.")
			return m, nil
		}
		m.reconcileQueue(state, "")
		switch state.Task.Status {
		case core.TaskRunning, core.TaskQueued:
			m.addSystemEntry("Finish pending tasks first")
			return m, nil
		case core.TaskPaused:
			m.addSystemEntry("Resume or discard paused tasks first")
			return m, nil
		}
		if m.run.submissionsInFlight == 0 {
			m.run.processing = false
		}
	}
	if m.taskBusy() {
		m.addSystemEntry("Finish pending tasks first")
		return m, nil
	}
	if m.hasPausedTask() {
		m.addSystemEntry("Resume or discard paused tasks first")
		return m, nil
	}
	if m.activeQuestion != nil || m.activeApproval != nil || m.activePlanReview != nil {
		m.addSystemEntry("Finish the pending interaction first")
		return m, nil
	}

	if m.planMode {
		// The footer shows the mode; a transcript line would only repeat it.
		m.planMode = false
	} else {
		if mgr := m.goalManager(); mgr != nil && m.sessionID != "" {
			if goal, err := mgr.Get(context.Background(), m.sessionID); err == nil && goal != nil && goal.Status == goals.StatusActive {
				if _, err := mgr.Pause(context.Background(), m.sessionID); err != nil {
					m.addSystemEntry("Failed to pause goal before entering Plan mode: " + err.Error())
					return m, nil
				}
				m.refreshGoal()
			}
		}
		m.planMode = true
	}
	if m.orchestrator.Enabled {
		m.refreshMainContextWindow()
	}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

// handlePermissionsCommand handles the /permissions command.
func (m *tuiModel) handlePermissionsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Permission management is unavailable.")
		return m, nil
	}
	if len(parts) > 1 {
		mode, err := slashcmd.ParsePermissionMode(parts[1])
		if err != nil {
			m.addSystemEntry("Unknown permission mode. Choose: `" + strings.Join(slashcmd.PermissionModeNames(), "`, `") + "`.")
			return m, nil
		}
		m.setSessionPermission(mode)
		return m, nil
	}
	return m.openPermissionPicker()
}

func (m *tuiModel) setSessionPermission(mode core.PermissionMode) {
	if m.planMode {
		m.savePermissionPair(m.permissionMode, mode, false, true)
		return
	}
	if m.sessionID == "" {
		m.pendingPermission = mode
	} else if err := m.client.SetSessionPermissionMode(context.Background(), m.sessionID, mode); err != nil {
		m.addSystemEntry("Failed to set permission mode: " + err.Error())
		return
	}
	m.permissionMode = mode
	m.addSystemEntry(fmt.Sprintf("Permissions · %s", mode))
}

type toolchainsModalState struct {
	configured []string
	detected   []toolchains.Candidate
	scroll     int
	notice     string
}

func (m *tuiModel) openToolchainsModal() (tea.Model, tea.Cmd) {
	if m.toolchains == nil {
		m.addSystemEntry("Command toolchain configuration is unavailable.")
		return m, nil
	}
	m.modals.open()
	m.modals.toolchains = &toolchainsModalState{
		configured: append([]string(nil), m.toolchains.CommandToolchainPaths()...),
		detected:   toolchains.Detect(),
	}
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleToolchainsModalKeyPress(keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.toolchains
	if p == nil {
		return m, nil
	}
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.toolchains = nil
		m.updateLayout()
		return m, nil
	case "up", "k":
		p.scroll = max(0, p.scroll-1)
		m.updateLayout()
		return m, nil
	case "down", "j":
		p.scroll++
		m.updateLayout()
		return m, nil
	case "d":
		p.detected = toolchains.Detect()
		p.notice = fmt.Sprintf("Detected %d host toolchain(s)", len(p.detected))
		m.updateLayout()
		return m, nil
	case "r", "enter":
		if m.settingsStore == nil {
			p.notice = "Failed to save toolchains: settings store unavailable"
			m.updateLayout()
			return m, nil
		}
		roots, err := m.settingsStore.RefreshToolchains(m.client.Workspace(), m.toolchains)
		if err != nil {
			p.notice = err.Error()
		} else {
			p.configured = append([]string(nil), roots...)
			p.detected = toolchains.Detect()
			p.notice = fmt.Sprintf("Refreshed %d toolchain(s)", len(roots))
		}
		m.updateLayout()
		return m, nil
	default:
		return m, nil
	}
}

// handleToolchainsCommand handles the /toolchains command.
func (m *tuiModel) handleToolchainsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Toolchain management is unavailable.")
		return m, nil
	}
	if len(parts) == 1 {
		return m.openToolchainsModal()
	}
	subcmd := strings.ToLower(strings.TrimSpace(parts[1]))
	switch subcmd {
	case "list":
		if m.toolchains == nil {
			m.addSystemEntry("Command toolchain configuration is unavailable.")
			return m, nil
		}
		current := m.toolchains.CommandToolchainPaths()
		if len(current) == 0 {
			m.addSystemEntry("No command toolchains configured for this workspace. Use `/toolchains detect` or `/toolchains refresh`.")
			return m, nil
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("**Configured Toolchains (%d):**", len(current)))
		for _, p := range current {
			lines = append(lines, fmt.Sprintf("- `%s`", p))
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
		return m, nil

	case "detect":
		candidates := toolchains.Detect()
		if len(candidates) == 0 {
			m.addSystemEntry("No host toolchains detected on PATH.")
			return m, nil
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("**Detected Host Toolchains (%d):**", len(candidates)))
		for _, c := range candidates {
			lines = append(lines, fmt.Sprintf("- **%s**: `%s` (root: `%s`)", c.Name, c.Executable, c.RootInfo()))
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
		return m, nil

	case "refresh":
		roots, err := m.settingsStore.RefreshToolchains(m.client.Workspace(), m.toolchains)
		if err != nil {
			m.addSystemEntry(err.Error())
			return m, nil
		}
		var lines []string
		lines = append(lines, fmt.Sprintf("**Refreshed Toolchains (%d):**", len(roots)))
		for _, p := range roots {
			lines = append(lines, fmt.Sprintf("- `%s`", p))
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
		return m, nil

	default:
		m.addSystemEntry("Unknown toolchains subcommand. Usage: `/toolchains [list|detect|refresh]`.")
		return m, nil
	}
}

func (m *tuiModel) applyModelChoiceWithBudget(profile string, budget core.SessionSettings) (tea.Model, tea.Cmd) {
	profiles := m.client.ListModelProfiles()
	option, valid := settings.FindModelChoice(profiles, profile)
	if !valid {
		if internalProfile(profile) {
			m.addSystemEntry("Model is no longer available. Reopen /model and choose another.")
			return m, nil
		}
		var names []string
		for _, p := range profiles {
			names = append(names, modelPickerLabel(p))
		}
		m.addSystemEntry(fmt.Sprintf("Unknown model profile `%s`. Available profiles: %s", profile, strings.Join(names, ", ")))
		return m, nil
	}
	if err := m.selectModelAndBudget(option.Profile, budget.ContextWindow, budget.MaxOutputTokens, budget.AutoCompact, budget.AutoCompactThreshold); err != nil {
		m.addSystemEntry("Failed to set model: " + err.Error())
		return m, nil
	}
	msg := fmt.Sprintf("Model · `%s`", modelPickerLabel(option))
	if budget.ContextWindow != nil && *budget.ContextWindow > 0 {
		msg += fmt.Sprintf(" · Context `%s`", formatTokenCount(*budget.ContextWindow))
	}
	if budget.MaxOutputTokens != nil && *budget.MaxOutputTokens > 0 {
		msg += fmt.Sprintf(" · Output `%s`", formatTokenCount(*budget.MaxOutputTokens))
	}
	if budget.AutoCompact != nil && !*budget.AutoCompact {
		msg += " · Compact `off`"
	} else if budget.AutoCompactThreshold != nil {
		msg += fmt.Sprintf(" · Compact `%s`", formatPercent(*budget.AutoCompactThreshold))
	}
	m.addSystemEntry(msg)
	m.updateLayout()
	return m, nil
}

// handleModelCommand handles the /model command.
func (m *tuiModel) handleModelCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Model switching is unavailable.")
		return m, nil
	}
	if len(parts) > 2 {
		budget := m.currentSessionBudgetSettings()
		rawCtx := strings.TrimSpace(parts[2])
		if strings.EqualFold(rawCtx, "auto") || strings.EqualFold(rawCtx, "default") {
			budget.ContextWindow = nil
		} else {
			value, ok := parseTokenCount(rawCtx)
			if !ok {
				m.addSystemEntry(fmt.Sprintf("Invalid context window `%s`. Use a positive token count like `128K`, `512K`, `1M`, or `auto`.", rawCtx))
				return m, nil
			}
			budget.ContextWindow = &value
		}
		return m.applyModelChoiceWithBudget(parts[1], budget)
	}
	if len(parts) > 1 {
		profiles := m.client.ListModelProfiles()
		option, valid := settings.FindModelChoice(profiles, parts[1])
		if valid {
			if err := m.selectModelProfile(option.Profile); err != nil {
				m.addSystemEntry("Failed to set model: " + err.Error())
			} else {
				m.addSystemEntry(fmt.Sprintf("Model · `%s`", modelPickerLabel(option)))
				m.updateLayout()
			}
		} else {
			if internalProfile(parts[1]) {
				m.addSystemEntry("Model is no longer available. Reopen /model and choose another.")
				return m, nil
			}
			var names []string
			for _, p := range profiles {
				names = append(names, modelPickerLabel(p))
			}
			m.addSystemEntry(fmt.Sprintf("Unknown model profile `%s`. Available profiles: %s", parts[1], strings.Join(names, ", ")))
		}
	} else {
		return m.openModelPicker()
	}
	return m, nil
}

func (m *tuiModel) activePermission() core.PermissionMode {
	if m.planMode && m.planPermission != "" {
		return m.planPermission
	}
	return m.permissionMode
}
func (m *tuiModel) savePermissionPair(normal, plan core.PermissionMode, setNormal, setPlan bool) {
	if m.sessionID == "" {
		if setNormal {
			m.pendingPermission = normal
		}
		if setPlan {
			m.pendingPlanPermission = plan
		}
	} else if err := m.mutateSessionSettings(func(s *core.SessionSettings) error {
		if setNormal {
			s.PermissionMode = string(normal)
		}
		if setPlan {
			var err error
			s.Extensions, err = workflowplan.SetPreferredPermissionMode(s.Extensions, plan)
			return err
		}
		return nil
	}); err != nil {
		m.addSystemEntry("Failed to save permissions: " + err.Error())
		return
	}
	if setNormal {
		m.permissionMode = normal
	}
	if setPlan {
		m.planPermission = plan
	}
	m.addSystemEntry(fmt.Sprintf("Normal · %s   Plan · %s", m.permissionMode, m.planPermission))
}
