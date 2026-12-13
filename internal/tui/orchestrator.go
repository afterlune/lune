package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	core "github.com/afterlune/lune/core"
	"github.com/charmbracelet/x/ansi"
)

const (
	choosePlanning = iota
	planningEffort
	chooseExecution
	executionEffort
	chooseSubagent
	subagentEffort
	planExecution
	confirmOrchestrator
	editOrchestrator
)

type orchestratorPicker struct {
	draft          core.OrchestratorSettings
	profiles       []core.ModelOption
	picker         *ActiveModelPicker
	step, selected int
	editing        bool
}

func (p *orchestratorPicker) role() (string, *core.RoleModel) {
	switch p.step / 2 {
	case 0:
		return "Planning", &p.draft.Planning
	case 1:
		return "Execution", &p.draft.Execution
	default:
		return "Subagent", &p.draft.Subagent
	}
}

func (m *tuiModel) openOrchestrator() (tea.Model, tea.Cmd) {
	if m.client == nil || m.taskBusy() || m.hasPausedTask() || m.activeCardKind() != cardNone {
		m.addSystemEntry("Finish the current interaction before changing Orchestrator.")
		return m, nil
	}
	p := &orchestratorPicker{draft: m.orchestrator, profiles: m.client.ListModelProfiles()}
	if len(p.profiles) == 0 {
		m.addSystemEntry("No model profiles are configured.")
		return m, nil
	}
	if p.draft.Planning.Profile == "" {
		for _, profile := range p.profiles {
			if profile.Profile == m.currentModelProfile || profile.Model == m.currentModelProfile {
				role := core.RoleModel{Profile: profile.Profile}
				p.draft.Planning, p.draft.Execution, p.draft.Subagent = role, role, role
				if profile.Profile == m.currentModelProfile {
					break
				}
			}
		}
	}
	if p.draft.Enabled {
		p.move(editOrchestrator)
	} else {
		p.move(choosePlanning)
	}
	m.modals.close()
	m.input.autocompleteOpen = false
	m.orchestratorPicker = p
	m.updateLayout()
	return m, nil
}

func (p *orchestratorPicker) move(step int) {
	p.step, p.selected = step, 0
	_, role := p.role()
	p.picker = nil
	switch step {
	case choosePlanning, chooseExecution, chooseSubagent:
		p.picker = newModelPicker(p.profiles, role.Profile)
	case planningEffort, executionEffort, subagentEffort:
		p.selected = -1
		for i, opt := range reasoningEffortOptions() {
			if opt.Value == role.Effort {
				p.selected = i
				break
			}
		}
	case planExecution:
		if p.draft.AutoExecute {
			p.selected = 1
		}
	}
}

func (p *orchestratorPicker) choices() (string, []string) {
	switch p.step {
	case planExecution:
		return "Plan Execution", []string{"Ask before executing", "Execute automatically in this conversation"}
	case editOrchestrator:
		last := "Disable Orchestrator"
		if !p.draft.Enabled {
			last = "Back to confirmation"
		}
		return "Edit selections", []string{"Edit Planning", "Edit Execution", "Edit Subagent", "Edit Plan Execution", last}
	default:
		action := "Enable Orchestrator"
		if p.draft.Enabled {
			action = "Save changes"
		}
		return "Confirm selections", []string{action, "Edit selections", "Cancel"}
	}
}

func (m *tuiModel) handleOrchestratorKey(key string) (tea.Model, tea.Cmd) {
	p := m.orchestratorPicker
	if p.picker != nil && key != "esc" && key != "ctrl+c" {
		id, back := p.picker.key(key, m.modelVisibleRows())
		if id != "" {
			_, role := p.role()
			role.Profile = id
			p.move(p.step + 1)
		}
		if !back {
			m.updateLayout()
			return m, nil
		}
		key = "backspace"
	}
	if p.step < planExecution && p.step%2 == 1 && key != "backspace" && key != "esc" && key != "ctrl+c" {
		if effort, apply := adjustEffort(key, &p.selected, true); apply {
			_, role := p.role()
			role.Effort = effort
			if p.editing {
				p.move(confirmOrchestrator)
			} else {
				p.move(p.step + 1)
			}
		}
		m.updateLayout()
		return m, nil
	}
	_, options := p.choices()
	switch key {
	case "esc", "ctrl+c", "q":
		m.orchestratorPicker = nil
	case "up", "k":
		p.selected = (p.selected + len(options) - 1) % len(options)
	case "down", "j":
		p.selected = (p.selected + 1) % len(options)
	case "left", "backspace":
		switch {
		case p.step == editOrchestrator:
			p.move(confirmOrchestrator)
		case p.editing && (p.step%2 == 0 || p.step == confirmOrchestrator):
			p.move(editOrchestrator)
		case p.step > 0:
			p.move(p.step - 1)
			if p.picker != nil {
				p.picker.openProvider()
			}
		}
	case "enter":
		switch p.step {
		case editOrchestrator:
			if p.selected == 4 {
				if p.draft.Enabled {
					m.applyOrchestrator(false)
				} else {
					p.move(confirmOrchestrator)
				}
			} else {
				p.editing = true
				p.move(p.selected * 2)
			}
		case confirmOrchestrator:
			switch p.selected {
			case 0:
				m.applyOrchestrator(true)
			case 1:
				p.move(editOrchestrator)
			case 2:
				m.orchestratorPicker = nil
			}
		case planExecution:
			p.draft.AutoExecute = p.selected == 1
			p.move(confirmOrchestrator)
		}
	}
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) applyOrchestrator(enable bool) {
	next := m.orchestratorPicker.draft
	if !enable {
		next = m.orchestrator
	}
	next.Enabled = enable
	if m.taskBusy() || m.hasPausedTask() {
		m.addSystemEntry("Orchestrator cannot change during a task.")
		return
	}
	if enable {
		for _, role := range []core.RoleModel{next.Planning, next.Execution, next.Subagent} {
			if !m.profileExists(role.Profile) {
				m.addSystemEntry("A model is no longer available. Reopen /orchestrator and select another model.")
				return
			}
		}
	}
	if err := m.mutateSessionSettings(func(s *core.SessionSettings) { s.Orchestrator = next }); err != nil {
		m.addSystemEntry("Could not update Orchestrator: " + err.Error())
		return
	}
	m.orchestrator = next
	m.orchestratorPicker = nil
	m.saveLastSessionDefaults()
	m.refreshMainContextWindow()
	if enable {
		m.addSystemEntry("Orchestrator enabled.")
	} else {
		m.addSystemEntry("Orchestrator disabled. Restored single-model settings.")
	}
}

func effortLabel(effort string) string {
	if effort == "" {
		return "Default"
	}
	return effort
}

func (m *tuiModel) activeProfile() string {
	if m.orchestrator.Enabled {
		return m.orchestrator.Lead(m.planMode).Profile
	}
	return m.currentModelProfile
}

func renderOrchestrator(m *tuiModel, width int) string {
	p := m.orchestratorPicker
	heading := "Orchestrator"
	if p.step < confirmOrchestrator {
		heading += fmt.Sprintf(" · %d/7", p.step+1)
	}
	if p.step < planExecution {
		name, role := p.role()
		heading += " · " + name
		if p.picker != nil {
			return p.picker.render(heading, width, m.modelVisibleRows())
		}
		return renderEffortSlider(heading+" · "+profileName(p.profiles, role.Profile), role.Effort, p.selected, true, width)
	}
	title, options := p.choices()
	lines := []string{styleTextPrimary().Bold(true).Render(heading)}
	clean := func(text string) string { return sanitizeAndTruncateLine(text, max(10, width-8)) }
	if p.step >= confirmOrchestrator {
		for _, item := range []struct {
			name string
			role core.RoleModel
		}{{"Planning", p.draft.Planning}, {"Execution", p.draft.Execution}, {"Subagent", p.draft.Subagent}} {
			name := profileName(p.profiles, item.role.Profile)
			effort := effortLabel(item.role.Effort)
			if width < 40 {
				lines = append(lines, clean(item.name+" · "+effort), "  "+clean(name))
				continue
			}
			space := width - 4 - 16 - lipgloss.Width(effort)
			name = ansi.Truncate(name, space-2, "…")
			lines = append(lines, fmt.Sprintf("%-16s%s%s%s", item.name, name, strings.Repeat(" ", space-lipgloss.Width(name)), styleTextMuted().Render(effort)))
		}
		mode := "Manual"
		if p.draft.AutoExecute {
			mode = "Automatic"
		}
		lines = append(lines, clean("Plan Execution  "+mode))
	}
	lines = append(lines, styleTextPrimary().Bold(true).Render(clean(title)))
	visible := min(8, len(options))
	if m.layoutReady {
		visible = min(visible, max(1, m.overlayMaxRows-len(lines)-3))
	}
	start := max(0, p.selected-visible+1)
	for i := start; i < min(len(options), start+visible); i++ {
		label := clean(options[i])
		if i == p.selected {
			lines = append(lines, styleSelectedRow().Render("› "+label))
		} else {
			lines = append(lines, "  "+label)
		}
	}
	if p.step == planExecution {
		detail := "Choose how to proceed after reviewing the plan."
		if p.selected == 1 {
			detail = "Skip plan review. Tool permissions still apply."
		}
		lines = append(lines, styleTextMuted().Render(clean(detail)))
	}
	if p.step >= confirmOrchestrator && !m.delegationEnabled() {
		lines = append(lines, styleTextMuted().Render(clean("Subagent saved · delegation disabled")))
	}
	lines = append(lines, styleTextMuted().Render(clean("↑↓ select · enter confirm · ← back · esc cancel")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}
