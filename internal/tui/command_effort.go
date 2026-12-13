package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/core"
)

// reasoningEffortOptions returns the selectable reasoning-effort levels in display order.
func reasoningEffortOptions() []ReasoningEffortOption {
	return []ReasoningEffortOption{
		{Value: "none", Label: "none", Description: "Disable reasoning"},
		{Value: "minimal", Label: "minimal", Description: "Minimal reasoning tokens"},
		{Value: "low", Label: "low", Description: "Faster, lighter reasoning"},
		{Value: "medium", Label: "medium", Description: "Balanced reasoning"},
		{Value: "high", Label: "high", Description: "Deeper reasoning"},
		{Value: "xhigh", Label: "xhigh", Description: "Extra-deep reasoning"},
		{Value: "max", Label: "max", Description: "Maximum reasoning budget"},
	}
}

// normalizeReasoningEffort accepts only explicit reasoning levels.
func normalizeReasoningEffort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(raw)), true
	}
	return "", false
}

// openEffortPicker opens the interactive reasoning-effort selector.
func (m *tuiModel) openEffortPicker() {
	if card := m.activeCardKind(); card != cardNone && card != cardEffort {
		m.addSystemEntry("Reasoning effort picker can only be opened after the pending interaction is resolved.")
		return
	}
	current := m.currentReasoningEffort()
	m.reasoningEffort = current
	selected := 0
	for i, opt := range reasoningEffortOptions() {
		if opt.Value == current {
			selected = i
			break
		}
	}
	// The effort picker is not a modal overlay, but opening it still closes any
	// overlay so two panels never share the screen.
	m.modals.close()
	m.effortPicker = &ActiveEffortPicker{Selected: selected}
	m.updateLayout()
}

// mutateSessionSettings updates only the requested session settings, preserving
// all other fields already stored on the session.
func (m *tuiModel) mutateSessionSettings(mutate func(*core.SessionSettings)) error {
	return m.applySessionSettings(context.Background(), m.sessionID, mutate)
}

// applySessionSettings updates one session's settings by id, so a session that is
// not bound to the model yet can still be configured.
func (m *tuiModel) applySessionSettings(ctx context.Context, sessionID string, mutate func(*core.SessionSettings)) error {
	if m.client == nil || sessionID == "" {
		return nil
	}
	saved, err := m.client.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	settings := saved.Settings
	mutate(&settings)
	return m.client.SetSessionSettings(ctx, sessionID, settings)
}

// applyReasoningEffort persists and applies a reasoning-effort level.
func (m *tuiModel) applyReasoningEffort(value string) (tea.Model, tea.Cmd) {
	if err := m.mutateSessionSettings(func(settings *core.SessionSettings) {
		settings.ReasoningEffort = value
	}); err != nil {
		m.addSystemEntry("Failed to update reasoning effort: " + err.Error())
		m.updateLayout()
		return m, nil
	}
	m.reasoningEffort = value
	m.saveLastSessionDefaults()
	m.addSystemEntry(fmt.Sprintf("Reasoning effort set to `%s`.", value))
	m.updateLayout()
	return m, nil
}

// handleEffortCommand opens the interactive effort picker, or sets a level directly
// when an explicit level is supplied.
func (m *tuiModel) handleEffortCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.orchestrator.Enabled {
		m.addSystemEntry("Use /orchestrator to edit reasoning effort for each role.")
		return m, nil
	}
	if len(parts) == 1 {
		m.openEffortPicker()
		return m, nil
	}
	value, ok := normalizeReasoningEffort(parts[1])
	if !ok {
		m.addSystemEntry(fmt.Sprintf("Invalid reasoning effort `%s`. Valid levels: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`.", parts[1]))
		return m, nil
	}
	return m.applyReasoningEffort(value)
}

// The provider default sits before level 1 and is only offered by Orchestrator.
func adjustEffort(key string, selected *int, withDefault bool) (string, bool) {
	lo := 0
	if withDefault {
		lo = -1
	}
	options := reasoningEffortOptions()
	switch key {
	case "left", "down", "h", "j":
		*selected = max(lo, *selected-1)
		return "", false
	case "right", "up", "l", "k":
		*selected = min(len(options)-1, *selected+1)
		return "", false
	case "enter":
	default:
		if len(key) != 1 || key[0] < '0' || key[0] > '7' {
			return "", false
		}
		i := int(key[0]-'0') - 1
		if i < lo {
			return "", false
		}
		*selected = i
	}
	if *selected < 0 {
		return "", true
	}
	return options[*selected].Value, true
}
