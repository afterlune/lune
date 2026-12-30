package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/goalcmd"
)

type goalModalState struct {
	focus            int // create mode: 0 = objective, 1 = budget
	objective        string
	budgetTokens     int64 // 0 = Off
	editingObjective bool
	editingBudget    bool
	editingBudgetRaw bool
	budgetInput      string
	confirmClear     bool
	notice           string
}

func (p *goalModalState) acceptsTextInput() bool {
	return p != nil && (p.editingObjective || (!p.editingBudget && !p.confirmClear && p.focus == 0))
}

func (m *tuiModel) openGoalModal() (tea.Model, tea.Cmd) {
	m.refreshGoal()
	p := &goalModalState{}
	if m.run.goal != nil {
		p.objective = m.run.goal.Objective
		if m.run.goal.TokenBudget != nil && *m.run.goal.TokenBudget > 0 {
			p.budgetTokens = *m.run.goal.TokenBudget
		}
		p.focus = -1
	}
	m.modals.open()
	m.modals.goal = p
	m.input.autocompleteOpen = false
	m.updateLayout()
	return m, nil
}

func (p *goalModalState) budgetEditInitialValue() string {
	if p.budgetTokens <= 0 {
		return ""
	}
	return formatTokenCount(p.budgetTokens)
}

func (p *goalModalState) commitBudgetInput() bool {
	raw := strings.TrimSpace(p.budgetInput)
	if raw == "" || strings.EqualFold(raw, "off") || raw == "0" {
		p.budgetTokens = 0
		p.editingBudgetRaw = false
		p.budgetInput = ""
		p.notice = ""
		return true
	}
	v, ok := parseTokenCount(raw)
	if !ok {
		p.notice = "budget must be a positive token count like 250K, 1.5M, or off"
		return false
	}
	p.budgetTokens = v
	p.editingBudgetRaw = false
	p.budgetInput = ""
	p.notice = ""
	return true
}

func (m *tuiModel) handleGoalModalKeyPress(msg tea.KeyPressMsg, keyStr string) (tea.Model, tea.Cmd) {
	p := m.modals.goal
	if p == nil {
		return m, nil
	}
	goal := m.run.goal

	if p.confirmClear {
		switch strings.ToLower(keyStr) {
		case "y", "enter":
			m.modals.goal = nil
			m.updateLayout()
			return m.handleGoalCommand("/goal clear")
		case "n", "esc", "q":
			p.confirmClear = false
			p.notice = ""
			m.updateLayout()
		}
		return m, nil
	}

	if p.editingBudget {
		if p.editingBudgetRaw {
			switch keyStr {
			case "esc":
				p.editingBudgetRaw = false
				p.budgetInput = ""
				p.notice = ""
			case "ctrl+u":
				p.budgetInput = ""
				p.notice = ""
			case "backspace":
				if len(p.budgetInput) > 0 {
					r := []rune(p.budgetInput)
					p.budgetInput = string(r[:len(r)-1])
				}
			case "enter":
				p.commitBudgetInput()
			default:
				text := msg.Key().Text
				if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
					text = string(msg.Key().Code)
				}
				if text != "" && len(p.budgetInput) < 16 {
					p.budgetInput += cleanToolInline(text)
				}
			}
			m.updateLayout()
			return m, nil
		}
		spec := goalBudgetSliderSpec(p.budgetTokens)
		switch strings.ToLower(keyStr) {
		case "esc", "q":
			p.editingBudget = false
			p.notice = ""
			m.updateLayout()
			return m, nil
		case "left", "h":
			p.budgetTokens = sliderStepValue(spec, p.budgetTokens, -1, false)
			m.updateLayout()
			return m, nil
		case "right", "l":
			p.budgetTokens = sliderStepValue(spec, p.budgetTokens, 1, false)
			m.updateLayout()
			return m, nil
		case "shift+left", "pgdown":
			p.budgetTokens = sliderStepValue(spec, p.budgetTokens, -1, true)
			m.updateLayout()
			return m, nil
		case "shift+right", "pgup":
			p.budgetTokens = sliderStepValue(spec, p.budgetTokens, 1, true)
			m.updateLayout()
			return m, nil
		case "0", "o":
			p.budgetTokens = 0
			m.updateLayout()
			return m, nil
		case "e", "i":
			p.editingBudgetRaw = true
			p.budgetInput = p.budgetEditInitialValue()
			p.notice = ""
			m.updateLayout()
			return m, nil
		case "enter":
			tokens := p.budgetTokens
			m.modals.goal = nil
			m.updateLayout()
			if tokens <= 0 {
				return m.handleGoalCommand("/goal budget off")
			}
			return m.handleGoalCommand(fmt.Sprintf("/goal budget %d", tokens))
		default:
			if len(keyStr) == 1 && ((keyStr[0] >= '1' && keyStr[0] <= '9') || keyStr[0] == '.') {
				p.editingBudgetRaw = true
				p.budgetInput = keyStr
				p.notice = ""
				m.updateLayout()
			}
		}
		return m, nil
	}

	if goal == nil {
		if m.planMode {
			if keyStr == "esc" || keyStr == "q" || keyStr == "enter" {
				m.modals.goal = nil
				m.updateLayout()
			}
			return m, nil
		}
		// Create mode
		if p.editingBudgetRaw {
			switch keyStr {
			case "esc":
				p.editingBudgetRaw = false
				p.budgetInput = ""
				p.notice = ""
			case "ctrl+u":
				p.budgetInput = ""
				p.notice = ""
			case "tab", "shift+tab":
				if p.commitBudgetInput() {
					p.focus = 0
				}
			case "backspace":
				if len(p.budgetInput) > 0 {
					r := []rune(p.budgetInput)
					p.budgetInput = string(r[:len(r)-1])
				}
			case "enter":
				p.commitBudgetInput()
			default:
				text := msg.Key().Text
				if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
					text = string(msg.Key().Code)
				}
				if text != "" && len(p.budgetInput) < 16 {
					p.budgetInput += cleanToolInline(text)
				}
			}
			m.updateLayout()
			return m, nil
		}
		switch keyStr {
		case "esc":
			m.modals.goal = nil
			m.updateLayout()
			return m, nil
		case "tab", "shift+tab", "up", "down":
			p.focus = 1 - p.focus
			p.notice = ""
			m.updateLayout()
			return m, nil
		case "enter":
			obj := strings.TrimSpace(p.objective)
			if obj == "" {
				p.notice = "Enter an objective first"
				p.focus = 0
				m.updateLayout()
				return m, nil
			}
			m.modals.goal = nil
			m.updateLayout()
			cmd := "/goal -- " + obj
			if p.budgetTokens > 0 {
				cmd = fmt.Sprintf("/goal --tokens %d -- %s", p.budgetTokens, obj)
			}
			return m.handleGoalCommand(cmd)
		}
		if p.focus == 1 {
			spec := goalBudgetSliderSpec(p.budgetTokens)
			switch strings.ToLower(keyStr) {
			case "left", "h":
				p.budgetTokens = sliderStepValue(spec, p.budgetTokens, -1, false)
				m.updateLayout()
			case "right", "l":
				p.budgetTokens = sliderStepValue(spec, p.budgetTokens, 1, false)
				m.updateLayout()
			case "shift+left", "pgdown":
				p.budgetTokens = sliderStepValue(spec, p.budgetTokens, -1, true)
				m.updateLayout()
			case "shift+right", "pgup":
				p.budgetTokens = sliderStepValue(spec, p.budgetTokens, 1, true)
				m.updateLayout()
			case "0", "o":
				p.budgetTokens = 0
				m.updateLayout()
			case "e", "i":
				p.editingBudgetRaw = true
				p.budgetInput = p.budgetEditInitialValue()
				p.notice = ""
				m.updateLayout()
			default:
				if len(keyStr) == 1 && ((keyStr[0] >= '1' && keyStr[0] <= '9') || keyStr[0] == '.') {
					p.editingBudgetRaw = true
					p.budgetInput = keyStr
					p.notice = ""
					m.updateLayout()
				}
			}
			return m, nil
		}
		switch keyStr {
		case "ctrl+u":
			p.objective = ""
			p.notice = ""
			m.updateLayout()
		case "backspace":
			if len(p.objective) > 0 {
				runes := []rune(p.objective)
				p.objective = string(runes[:len(runes)-1])
				p.notice = ""
				m.updateLayout()
			}
		default:
			text := msg.Key().Text
			if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
				text = string(msg.Key().Code)
			}
			if text != "" {
				p.objective += cleanToolInline(text)
				p.notice = ""
				m.updateLayout()
			}
		}
		return m, nil
	}

	if p.editingObjective {
		switch keyStr {
		case "esc":
			p.editingObjective = false
			p.objective = goal.Objective
			p.notice = ""
			m.updateLayout()
		case "ctrl+u":
			p.objective = ""
			m.updateLayout()
		case "backspace":
			if len(p.objective) > 0 {
				runes := []rune(p.objective)
				p.objective = string(runes[:len(runes)-1])
				m.updateLayout()
			}
		case "enter":
			obj := strings.TrimSpace(p.objective)
			if obj == "" {
				p.notice = "Objective cannot be empty"
				m.updateLayout()
				return m, nil
			}
			m.modals.goal = nil
			m.updateLayout()
			return m.handleGoalCommand("/goal edit " + obj)
		default:
			text := msg.Key().Text
			if text == "" && msg.Key().Code >= ' ' && msg.Key().Code <= '~' && msg.Key().Mod == 0 {
				text = string(msg.Key().Code)
			}
			if text != "" {
				p.objective += cleanToolInline(text)
				p.notice = ""
				m.updateLayout()
			}
		}
		return m, nil
	}

	// Manage mode
	switch strings.ToLower(keyStr) {
	case "esc", "q":
		m.modals.goal = nil
		m.updateLayout()
		return m, nil
	case "p", " ", "space", "enter":
		if goal.Status == goals.StatusActive {
			m.modals.goal = nil
			m.updateLayout()
			return m.handleGoalCommand("/goal pause")
		}
		if m.planMode {
			p.notice = "Exit Plan mode before resuming a goal."
			m.updateLayout()
			return m, nil
		}
		m.modals.goal = nil
		m.updateLayout()
		return m.handleGoalCommand("/goal resume")
	case "e":
		if m.planMode {
			p.notice = "Exit Plan mode before editing a goal."
			m.updateLayout()
			return m, nil
		}
		if goal.Status == goals.StatusActive {
			p.notice = "Pause the goal before editing it."
			m.updateLayout()
			return m, nil
		}
		p.editingObjective = true
		p.objective = goal.Objective
		p.notice = ""
		m.updateLayout()
		return m, nil
	case "b":
		if m.planMode {
			p.notice = "Exit Plan mode before changing the budget."
			m.updateLayout()
			return m, nil
		}
		p.editingBudget = true
		if goal.TokenBudget != nil && *goal.TokenBudget > 0 {
			p.budgetTokens = *goal.TokenBudget
		} else {
			p.budgetTokens = 0
		}
		p.editingBudgetRaw = false
		p.budgetInput = ""
		p.notice = ""
		m.updateLayout()
		return m, nil
	case "c", "d":
		p.confirmClear = true
		p.notice = ""
		m.updateLayout()
		return m, nil
	}
	return m, nil
}

func (m *tuiModel) goalManager() *goals.Manager {
	if m == nil || m.client == nil {
		return nil
	}
	return goals.NewManager(m.client)
}

type goalActionMsg struct {
	sessionID         string
	bindingGeneration uint64
	action            string
	err               error
}

func (m *tuiModel) handleGoalCommand(raw string) (tea.Model, tea.Cmd) {
	command, err := goalcmd.Parse(raw)
	if err != nil {
		m.addSystemEntry("Goal: " + err.Error())
		return m, nil
	}
	if m.planMode && !command.AllowedInPlan() {
		m.addSystemEntry("Exit Plan mode before starting or changing a goal.")
		return m, nil
	}
	if m.client == nil {
		m.addSystemEntry("Goal management is unavailable without a Core client.")
		return m, nil
	}
	if m.sessionID == "" && command.Action != "create" {
		m.addSystemEntry(goalcmd.Summary(nil))
		return m, nil
	}
	if command.Action == "show" {
		return m.openGoalModal()
	}
	if command.Action == "edit" && command.Objective == "" {
		m.refreshGoal()
		if m.run.goal == nil {
			m.addSystemEntry("No goal is set.")
			return m, nil
		}
		if m.run.goal.Status == goals.StatusActive {
			m.addSystemEntry("Pause the goal before editing it.")
			return m, nil
		}
		m.input.composer.SetValue("/goal edit " + m.run.goal.Objective)
		m.input.composer.CursorEnd()
		return m, nil
	}
	var subscription tea.Cmd
	if m.sessionID == "" {
		if err := m.ensureSession(context.Background()); err != nil {
			m.addSystemEntry("Failed to create goal session: " + err.Error())
			return m, nil
		}
		subscription = m.startRuntimeEventSubscription(true)
	}
	command.PermissionMode = m.permissionMode
	mgr, sessionID := m.goalManager(), m.sessionID
	bindingGeneration := m.bindingGeneration
	action := func() tea.Msg {
		if mgr == nil {
			return goalActionMsg{sessionID: sessionID, bindingGeneration: bindingGeneration, action: command.Action, err: fmt.Errorf("goal manager is unavailable")}
		}
		_, err := goalcmd.Apply(context.Background(), goalcmd.SessionAdapter(mgr, sessionID), command, false)
		return goalActionMsg{sessionID: sessionID, bindingGeneration: bindingGeneration, action: command.Action, err: err}
	}
	return m, tea.Batch(subscription, action)
}

func (m *tuiModel) refreshGoal() {
	if mgr := m.goalManager(); mgr != nil && m.sessionID != "" {
		if goal, err := mgr.Get(context.Background(), m.sessionID); err == nil {
			m.run.goal = goal
		}
	}
}

func (m *tuiModel) finishGoalAction(msg goalActionMsg) (tea.Model, tea.Cmd) {
	if msg.sessionID != m.sessionID || !m.matchesBinding(msg.bindingGeneration) {
		return m, nil
	}
	m.refreshGoal()
	if msg.err != nil {
		m.addSystemEntry("Goal: " + msg.err.Error())
		return m, nil
	}
	if msg.action == "clear" {
		m.addSystemEntry("Goal cleared.")
	} else {
		m.addSystemEntry(goalcmd.Summary(m.run.goal))
	}
	var wait tea.Cmd
	if m.runtime != nil {
		if view, err := m.runtime.ControlView(context.Background()); err == nil {
			m.restoreControlView(view)
			wait = m.waitForExecution(m.run.runningExecution)
		}
	}
	m.updateLayout()
	return m, tea.Batch(wait, tickClock())
}

func (m *tuiModel) goalFooter() string {
	if m.run.goal == nil {
		return ""
	}
	goal := m.run.goal
	text := "goal " + string(goal.Status)
	if goal.TokenBudget != nil {
		text += fmt.Sprintf(" %s/%s", formatCompactTokens(goal.TokensUsed), formatCompactTokens(*goal.TokenBudget))
	}
	if m.run.processing && goal.Status == goals.StatusActive {
		text += " · esc to pause"
	} else {
		text += " · /goal"
	}
	return text
}
