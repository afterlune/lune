package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/subagent"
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
			m.run.running = false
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

// handleToolchainsCommand handles the /toolchains command.
func (m *tuiModel) handleToolchainsCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Toolchain management is unavailable.")
		return m, nil
	}
	subcmd := ""
	if len(parts) > 1 {
		subcmd = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	switch subcmd {
	case "", "list":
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
			rootInfo := c.Root
			if rootInfo == "" {
				rootInfo = "(skipped: " + c.Note + ")"
			}
			lines = append(lines, fmt.Sprintf("- **%s**: `%s` (root: `%s`)", c.Name, c.Executable, rootInfo))
		}
		m.addSystemEntry(strings.Join(lines, "\n"))
		return m, nil

	case "refresh":
		roots := toolchains.AutoDetectRoots()
		// Persist before Core: a failure must leave the previous authorization in
		// place instead of granting toolchains that disappear on the next launch.
		if err := saveUserToolchains(m.client.Workspace(), roots); err != nil {
			m.addSystemEntry("Failed to save toolchains to user settings: " + err.Error() + "\nCore authorization unchanged. Fix user settings and run `/toolchains refresh` again.")
			return m, nil
		}
		if m.toolchains == nil {
			m.addSystemEntry("Command toolchain configuration is unavailable.")
			return m, nil
		}
		if err := m.toolchains.SetCommandToolchainPaths(roots); err != nil {
			m.addSystemEntry("Saved toolchains to user settings, but Core rejected them: " + err.Error())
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

// saveUserToolchains persists the workspace toolchain grant that Core enforces, so
// a settings failure is reported instead of silently diverging from Core.
func saveUserToolchains(workspace string, roots []string) error {
	store, err := settings.OpenUser()
	if err != nil {
		return err
	}
	saveErr := store.SaveWorkspaceCommandToolchainPaths(workspace, roots)
	if closeErr := store.Close(); saveErr == nil {
		saveErr = closeErr
	}
	return saveErr
}

// validateTuiModelProfile fails fast for a `-m` profile that does not exist, even
// while the session is still a draft.
func validateTuiModelProfile(client *core.Core, profile string) error {
	if client == nil {
		return fmt.Errorf("core client is unavailable")
	}
	for _, candidate := range client.ListModelProfiles() {
		if strings.EqualFold(candidate.Profile, profile) {
			return nil
		}
	}
	return fmt.Errorf("unknown model profile %q", profile)
}

// handleModelCommand handles the /model command.
func (m *tuiModel) handleModelCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.client == nil {
		m.addSystemEntry("Model switching is unavailable.")
		return m, nil
	}
	if len(parts) > 1 {
		targetProfile := parts[1]
		profiles := m.client.ListModelProfiles()
		valid := false
		label := targetProfile
		// Prefer an exact profile ID match; model IDs may be shared by profiles.
		for _, p := range profiles {
			if strings.EqualFold(p.Profile, targetProfile) {
				valid = true
				targetProfile = p.Profile
				label = modelPickerLabel(p)
				break
			}
		}
		if !valid {
			for _, p := range profiles {
				if strings.EqualFold(p.Model, targetProfile) {
					valid = true
					targetProfile = p.Profile
					label = modelPickerLabel(p)
					break
				}
			}
		}
		if valid {
			if m.sessionID == "" {
				if m.pendingModelProfile != targetProfile {
					m.fastMode = false
				}
				m.orchestrator.Enabled = false
				m.pendingModelProfile = targetProfile
				m.currentModelProfile = targetProfile
				m.refreshMainContextWindow()
				m.saveLastSessionDefaults()
				m.addSystemEntry(fmt.Sprintf("Model · `%s`", label))
				m.updateLayout()
				return m, nil
			}
			fast := m.fastMode
			err := m.mutateSessionSettings(func(settings *core.SessionSettings) {
				if settings.ModelProfile != targetProfile {
					settings.FastMode = false
				}
				if orch, orchErr := subagent.OrchestratorFromSession(*settings); orchErr == nil && orch.Enabled {
					orch.Enabled = false
					_ = subagent.SetOrchestratorOnSession(settings, orch)
				}
				settings.ModelProfile = targetProfile
				fast = settings.FastMode
			})
			if err != nil {
				m.addSystemEntry("Failed to set model: " + err.Error())
			} else {
				m.orchestrator.Enabled = false
				m.fastMode = fast
				m.currentModelProfile = targetProfile
				m.currentModel = m.client.ModelForSession(context.Background(), m.sessionID)
				m.refreshMainContextWindow()
				m.saveLastSessionDefaults()
				m.addSystemEntry(fmt.Sprintf("Model · `%s`", m.currentModelDisplayName()))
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
	} else if err := m.mutateSessionSettings(func(s *core.SessionSettings) {
		if setNormal {
			s.PermissionMode = string(normal)
		}
		if setPlan {
			var err error
			s.Extensions, err = workflowplan.SetPreferredPermissionMode(s.Extensions, plan)
			if err != nil {
				m.addSystemEntry("Failed to save permissions: " + err.Error())
				return
			}
		}
	}); err != nil {
		m.addSystemEntry("Failed to save permissions: " + err.Error())
		return
	}
	m.permissionMode, m.planPermission = normal, plan
	m.addSystemEntry(fmt.Sprintf("Normal · %s   Plan · %s", normal, plan))
}
