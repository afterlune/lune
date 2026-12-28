package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
	"github.com/charmbracelet/x/ansi"
)

// Orchestrator panel rows: three role rows share the same editable fields, the
// fourth controls plan execution, and the fifth carries the action.
const (
	orchestratorRowPlanning = iota
	orchestratorRowExecution
	orchestratorRowSubagent
	orchestratorRowPlanExecution
	orchestratorRowAction
	orchestratorRowCount
)

const (
	orchestratorFieldModel = iota
	orchestratorFieldEffort
	orchestratorFieldContext
	orchestratorFieldCompact
	orchestratorFieldCount
)

const (
	orchestratorEditNone = iota
	orchestratorEditModel
	orchestratorEditEffort
	orchestratorEditText
)

// orchestratorWideWidth is the narrowest panel that fits the role table.
const orchestratorWideWidth = 52

type orchestratorPicker struct {
	workspaceRoles subagent.OrchestratorSettings
	initial        subagent.OrchestratorSettings
	draft          subagent.OrchestratorSettings
	profiles       []core.ModelOption
	defaults       core.ContextDefaults
	session        core.SessionSettings
	row, field     int
	action         int
	editing        int
	picker         *ActiveModelPicker
	effort         int
	text           string
	err            string
}

func orchestratorRoleName(row int) string {
	switch row {
	case orchestratorRowPlanning:
		return "Planning"
	case orchestratorRowExecution:
		return "Execution"
	case orchestratorRowSubagent:
		return "Subagent"
	}
	return ""
}

func orchestratorFieldName(field int) string {
	switch field {
	case orchestratorFieldModel:
		return "Model"
	case orchestratorFieldEffort:
		return "Effort"
	case orchestratorFieldContext:
		return "Context"
	case orchestratorFieldCompact:
		return "Compact"
	}
	return ""
}

// role returns the draft role under the current row, or nil on non-role rows.
func (p *orchestratorPicker) role() *subagent.RoleModel {
	switch p.row {
	case orchestratorRowPlanning:
		return &p.draft.Planning
	case orchestratorRowExecution:
		return &p.draft.Execution
	case orchestratorRowSubagent:
		return &p.draft.Subagent
	}
	return nil
}

func (p *orchestratorPicker) roles() []*subagent.RoleModel {
	return []*subagent.RoleModel{&p.draft.Planning, &p.draft.Execution, &p.draft.Subagent}
}

func (p *orchestratorPicker) option(profile string) (core.ModelOption, bool) {
	for _, item := range p.profiles {
		if item.Profile == profile {
			return item, true
		}
	}
	return core.ModelOption{}, false
}

func (p *orchestratorPicker) actions() []string {
	if p.draft.Enabled {
		return []string{"Save changes", "Disable Orchestrator"}
	}
	return []string{"Enable", "Cancel"}
}

func (m *tuiModel) openOrchestrator() (tea.Model, tea.Cmd) {
	if m.client == nil || m.taskBusy() || m.hasPausedTask() || m.activeCardKind() != cardNone {
		m.addSystemEntry("Finish the pending interaction first")
		return m, nil
	}
	p := &orchestratorPicker{draft: m.orchestrator, profiles: m.client.ListModelProfiles(), defaults: m.client.ProjectContextDefaults()}
	p.initial = m.orchestrator
	if m.settingsStore != nil {
		last, err := m.settingsStore.LastSessionSettings(m.workspace)
		if err != nil {
			m.addSystemEntry("Cannot load role preferences: " + err.Error())
			return m, nil
		}
		p.workspaceRoles = last.Orchestrator
	}
	if len(p.profiles) == 0 {
		m.addSystemEntry("No model profiles")
		return m, nil
	}
	if m.sessionID != "" {
		saved, err := m.client.SessionMetadata(context.Background(), m.sessionID)
		if err != nil {
			m.addSystemEntry("Cannot load session settings: " + err.Error())
			return m, nil
		}
		p.session = saved.Settings
		p.initial, err = subagent.OrchestratorFromSession(saved.Settings)
		if err != nil {
			m.addSystemEntry("Cannot load roles: " + err.Error())
			return m, nil
		}
		p.draft = p.initial
	}
	if p.draft.Planning.Profile == "" {
		for _, profile := range p.profiles {
			if profile.Profile == m.currentModelProfile || profile.Model == m.currentModelProfile {
				role := subagent.RoleModel{Profile: profile.Profile}
				p.draft.Planning, p.draft.Execution, p.draft.Subagent = role, role, role
				if profile.Profile == m.currentModelProfile {
					break
				}
			}
		}
	}
	m.modals.close()
	m.input.autocompleteOpen = false
	m.orchestratorPicker = p
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) handleOrchestratorKey(key string) (tea.Model, tea.Cmd) {
	p := m.orchestratorPicker
	if p == nil {
		return m, nil
	}
	if key == "ctrl+c" {
		m.orchestratorPicker = nil
		m.updateLayout()
		return m, nil
	}
	switch p.editing {
	case orchestratorEditModel:
		if p.picker == nil {
			p.editing = orchestratorEditNone
			m.updateLayout()
			return m, nil
		}
		id, back := p.picker.key(key, m.modelVisibleRows())
		if id != "" {
			p.role().Profile = id
			p.editing, p.picker = orchestratorEditNone, nil
		} else if back {
			p.editing, p.picker = orchestratorEditNone, nil
		}
		m.updateLayout()
		return m, nil
	case orchestratorEditEffort:
		if key == "esc" || key == "backspace" {
			p.editing = orchestratorEditNone
			m.updateLayout()
			return m, nil
		}
		if value, apply := adjustEffort(key, &p.effort); apply {
			if role := p.role(); role != nil {
				role.Effort = value
			}
			p.editing = orchestratorEditNone
		}
		m.updateLayout()
		return m, nil
	case orchestratorEditText:
		p.typeKey(key)
		m.updateLayout()
		return m, nil
	}
	switch key {
	case "esc", "q":
		m.orchestratorPicker = nil
	case "ctrl+s":
		m.applyOrchestrator(true)
	case "tab":
		p.adjust(1)
	case "shift+tab":
		p.adjust(-1)
	case "up", "k":
		p.row = (p.row + orchestratorRowCount - 1) % orchestratorRowCount
	case "down", "j":
		p.row = (p.row + 1) % orchestratorRowCount
	case "left", "h":
		p.adjust(-1)
	case "right", "l":
		p.adjust(1)
	case "enter":
		m.activateOrchestrator()
	case "r", "R":
		p.resetField()
	}
	m.updateLayout()
	return m, nil
}

func (p *orchestratorPicker) adjust(delta int) {
	switch {
	case p.row <= orchestratorRowSubagent:
		p.field = (p.field + orchestratorFieldCount + delta) % orchestratorFieldCount
	case p.row == orchestratorRowPlanExecution:
		p.draft.AutoExecute = !p.draft.AutoExecute
	default:
		actions := p.actions()
		p.action = (p.action + len(actions) + delta) % len(actions)
	}
}

func (m *tuiModel) activateOrchestrator() {
	p := m.orchestratorPicker
	switch {
	case p.row <= orchestratorRowSubagent:
		role := p.role()
		switch p.field {
		case orchestratorFieldModel:
			p.picker = newModelPicker(p.profiles, role.Profile)
			p.editing = orchestratorEditModel
		case orchestratorFieldEffort:
			p.effort = effortIndex(role.Effort)
			p.editing = orchestratorEditEffort
		case orchestratorFieldContext:
			p.text, p.err = "", ""
			if role.ContextWindow != nil {
				p.text = formatTokenCount(*role.ContextWindow)
			}
			p.editing = orchestratorEditText
		case orchestratorFieldCompact:
			p.text, p.err = "", ""
			if role.AutoCompact != nil && !*role.AutoCompact {
				p.text = "off"
			} else if role.AutoCompactThreshold != nil {
				p.text = formatPercent(*role.AutoCompactThreshold)
			}
			p.editing = orchestratorEditText
		}
	case p.row == orchestratorRowPlanExecution:
		p.draft.AutoExecute = !p.draft.AutoExecute
	default:
		switch {
		case p.action == 0:
			m.applyOrchestrator(true)
		case p.draft.Enabled:
			m.applyOrchestrator(false)
		default:
			m.orchestratorPicker = nil
		}
	}
}

func (p *orchestratorPicker) resetField() {
	role := p.role()
	if role == nil {
		return
	}
	switch p.field {
	case orchestratorFieldEffort:
		role.Effort = ""
	case orchestratorFieldContext:
		role.ContextWindow = nil
	case orchestratorFieldCompact:
		role.AutoCompact, role.AutoCompactThreshold = nil, nil
	}
}

func (p *orchestratorPicker) typeKey(key string) {
	switch key {
	case "esc":
		p.editing, p.text, p.err = orchestratorEditNone, "", ""
	case "backspace":
		if p.text != "" {
			_, size := utf8.DecodeLastRuneInString(p.text)
			p.text = p.text[:len(p.text)-size]
		}
	case "enter":
		if err := p.commitText(); err != nil {
			p.err = err.Error()
			return
		}
		p.editing, p.text, p.err = orchestratorEditNone, "", ""
	default:
		if utf8.RuneCountInString(key) == 1 && len(p.text) < 12 {
			p.text += key
			p.err = ""
		}
	}
}

// commitText applies the typed context window or compaction policy. An empty
// value restores the inherited default.
func (p *orchestratorPicker) commitText() error {
	role := p.role()
	if role == nil {
		return nil
	}
	raw := strings.TrimSpace(p.text)
	switch p.field {
	case orchestratorFieldContext:
		if raw == "" {
			role.ContextWindow = nil
			return nil
		}
		value, ok := parseTokenCount(raw)
		if !ok {
			return fmt.Errorf("context window must be a positive token count such as 128K or 200000")
		}
		role.ContextWindow = &value
		return nil
	case orchestratorFieldCompact:
		if raw == "" {
			role.AutoCompact, role.AutoCompactThreshold = nil, nil
			return nil
		}
		if strings.EqualFold(raw, "off") {
			off := false
			role.AutoCompact, role.AutoCompactThreshold = &off, nil
			return nil
		}
		percent, ok := parsePercent(raw)
		if !ok {
			return fmt.Errorf("compaction must be 1-100%% or off")
		}
		ratio := percent / 100
		on := true
		role.AutoCompact, role.AutoCompactThreshold = &on, &ratio
		return nil
	}
	return nil
}

func effortIndex(effort string) int {
	if effort == "" {
		return -1
	}
	for i, option := range reasoningEffortOptions() {
		if option.Value == effort {
			return i
		}
	}
	return -1
}

// parseTokenCount accepts a plain token count or a K/M suffix (K=1000, M=1000000).
func parseTokenCount(raw string) (int64, bool) {
	text := strings.ToUpper(strings.TrimSpace(raw))
	multiplier := int64(1)
	switch {
	case strings.HasSuffix(text, "K"):
		multiplier, text = 1000, strings.TrimSuffix(text, "K")
	case strings.HasSuffix(text, "M"):
		multiplier, text = 1_000_000, strings.TrimSuffix(text, "M")
	}
	if text == "" || strings.ContainsAny(text, "+-.") {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	if value > 100_000_000/multiplier {
		return 0, false
	}
	return value * multiplier, true
}

func parsePercent(raw string) (float64, bool) {
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%"))
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value <= 0 || value > 100 || math.IsNaN(value) {
		return 0, false
	}
	return value, true
}

func formatTokenCount(value int64) string {
	switch {
	case value <= 0:
		return "unset"
	case value >= 1_000_000 && value%1_000_000 == 0:
		return strconv.FormatInt(value/1_000_000, 10) + "M"
	case value >= 1000 && value%1000 == 0:
		return strconv.FormatInt(value/1000, 10) + "K"
	default:
		return strconv.FormatInt(value, 10)
	}
}

func formatPercent(ratio float64) string {
	percent := math.Round(ratio*10000) / 100
	return strconv.FormatFloat(percent, 'f', -1, 64) + "%"
}

func (p *orchestratorPicker) defaultContextWindow(role subagent.RoleModel) int64 {
	option, _ := p.option(role.Profile)
	return p.defaults.WindowFor(option.ContextWindow, p.session.ContextWindow, role.ContextWindow)
}

func (p *orchestratorPicker) contextLabel(role subagent.RoleModel) (string, bool) {
	if role.ContextWindow != nil {
		return formatTokenCount(p.defaultContextWindow(role)), false
	}
	if window := p.defaultContextWindow(role); window > 0 {
		return formatTokenCount(window), true
	}
	return "unset", true
}

func (p *orchestratorPicker) effectiveCompact(role subagent.RoleModel) (bool, float64) {
	on, ratio := p.defaults.AutoCompact, p.defaults.AutoCompactThreshold
	if p.session.AutoCompact != nil {
		on = *p.session.AutoCompact
	}
	if p.session.AutoCompactThreshold != nil {
		ratio = *p.session.AutoCompactThreshold
	}
	if role.AutoCompact != nil {
		on = *role.AutoCompact
	}
	if role.AutoCompactThreshold != nil {
		ratio = *role.AutoCompactThreshold
	}
	if ratio <= 0 {
		ratio = core.DefaultAutoCompactThreshold
	}
	return on, ratio
}

func (p *orchestratorPicker) compactLabel(role subagent.RoleModel) (string, bool) {
	on, ratio := p.effectiveCompact(role)
	muted := role.AutoCompact == nil && role.AutoCompactThreshold == nil
	if !on {
		return "off", muted
	}
	return formatPercent(ratio), muted
}

func (m *tuiModel) applyOrchestrator(enable bool) {
	next := m.orchestratorPicker.draft
	if !enable {
		next = m.orchestratorPicker.initial
	}
	next.Enabled = enable
	if m.taskBusy() || m.hasPausedTask() {
		m.addSystemEntry("Orchestrator cannot change during a task.")
		return
	}
	if enable {
		for _, role := range []subagent.RoleModel{next.Planning, next.Execution, next.Subagent} {
			if !m.profileExists(role.Profile) {
				m.addSystemEntry("A model is no longer available. Reopen /orchestrator and select another model.")
				return
			}
		}
	}
	if err := m.mutateSessionSettings(func(s *core.SessionSettings) error {
		current, err := subagent.OrchestratorFromSession(*s)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, m.orchestratorPicker.initial) {
			return errors.New("role presets changed, reopen the editor")
		}
		return subagent.SetOrchestratorOnSession(s, next)
	}); err != nil {
		m.addSystemEntry("Could not update Orchestrator: " + err.Error())
		return
	}
	picker := m.orchestratorPicker
	m.orchestrator = next
	m.orchestratorPicker = nil
	m.remember(func(p settings.WorkspaceDefaults) error {
		return p.SetRoles(picker.workspaceRoles, subagent.MergeRoleChanges(picker.workspaceRoles, picker.initial, next))
	})
	m.refreshMainContextWindow()
	if enable {
		m.addSystemEntry("Orchestrator on")
	} else {
		m.addSystemEntry("Orchestrator off · Single model restored")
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

type orchestratorCell struct {
	text     string
	width    int
	selected bool
	muted    bool
	bold     bool
}

func renderOrchestratorRow(cells []orchestratorCell) string {
	rendered := make([]string, 0, len(cells))
	for _, cell := range cells {
		text := ansi.Truncate(cell.text, cell.width, "…")
		if pad := cell.width - ansi.StringWidth(text); pad > 0 {
			text += strings.Repeat(" ", pad)
		}
		switch {
		case cell.selected:
			text = styleSelectedRow().Render(text)
		case cell.muted:
			text = styleTextMuted().Render(text)
		case cell.bold:
			text = styleTextPrimary().Bold(true).Render(text)
		}
		rendered = append(rendered, text)
	}
	return strings.Join(rendered, " ")
}

func renderOrchestratorPanel(p *orchestratorPicker, width int) []string {
	inner := max(8, width-4)
	nameW, effortW, contextW, compactW := 9, 8, 8, 7
	modelW := inner - nameW - effortW - contextW - compactW - 4
	if modelW < 8 {
		return renderOrchestratorList(p, inner)
	}
	selected := func(row, field int) bool { return p.row == row && p.field == field }
	lines := []string{renderOrchestratorRow([]orchestratorCell{
		{text: "Role", width: nameW, muted: true},
		{text: "Model", width: modelW, muted: true},
		{text: "Effort", width: effortW, muted: true},
		{text: "Context", width: contextW, muted: true},
		{text: "Compact", width: compactW, muted: true},
	})}
	for row, role := range p.roles() {
		contextText, contextMuted := p.contextLabel(*role)
		compactText, compactMuted := p.compactLabel(*role)
		lines = append(lines, renderOrchestratorRow([]orchestratorCell{
			{text: orchestratorRoleName(row), width: nameW, bold: p.row == row},
			{text: profileName(p.profiles, role.Profile), width: modelW, selected: selected(row, orchestratorFieldModel)},
			{text: effortLabel(role.Effort), width: effortW, selected: selected(row, orchestratorFieldEffort)},
			{text: contextText, width: contextW, selected: selected(row, orchestratorFieldContext), muted: contextMuted},
			{text: compactText, width: compactW, selected: selected(row, orchestratorFieldCompact), muted: compactMuted},
		}))
	}
	planText := "Ask before executing"
	if p.draft.AutoExecute {
		planText = "Execute automatically"
	}
	labelW := nameW + modelW + 1
	valueW := effortW + contextW + compactW + 2
	lines = append(lines, "")
	lines = append(lines, renderOrchestratorRow([]orchestratorCell{
		{text: "After planning", width: labelW, bold: p.row == orchestratorRowPlanExecution},
		{text: "‹ " + planText + " ›", width: valueW, selected: p.row == orchestratorRowPlanExecution},
	}))
	actions := p.actions()
	lines = append(lines, renderOrchestratorRow([]orchestratorCell{
		{text: "Action", width: labelW, bold: p.row == orchestratorRowAction},
		{text: "‹ " + actions[min(p.action, len(actions)-1)] + " ›", width: valueW, selected: p.row == orchestratorRowAction},
	}))
	return lines
}

func renderOrchestratorList(p *orchestratorPicker, inner int) []string {
	selected := func(row, field int) bool { return p.row == row && p.field == field }
	var lines []string
	for row, role := range p.roles() {
		lines = append(lines, styleTextPrimary().Bold(true).Render(orchestratorRoleName(row)))
		contextText, contextMuted := p.contextLabel(*role)
		compactText, compactMuted := p.compactLabel(*role)
		for _, item := range []struct {
			field int
			text  string
			muted bool
		}{
			{orchestratorFieldModel, profileName(p.profiles, role.Profile), false},
			{orchestratorFieldEffort, effortLabel(role.Effort), false},
			{orchestratorFieldContext, contextText, contextMuted},
			{orchestratorFieldCompact, compactText, compactMuted},
		} {
			line := fmt.Sprintf("  %-8s %s", orchestratorFieldName(item.field), item.text)
			switch {
			case selected(row, item.field):
				line = styleSelectedRow().Render("› " + strings.TrimPrefix(line, " "))
			case item.muted:
				line = styleTextMuted().Render(line)
			}
			lines = append(lines, ansi.Truncate(line, inner, "…"))
		}
	}
	planText := "ask before executing"
	if p.draft.AutoExecute {
		planText = "execute automatically"
	}
	marker := " "
	if p.row == orchestratorRowPlanExecution {
		marker = "›"
	}
	lines = append(lines, ansi.Truncate(fmt.Sprintf("%s After planning: %s", marker, planText), inner, "…"))
	actions := p.actions()
	action := actions[min(p.action, len(actions)-1)]
	if p.row == orchestratorRowAction {
		lines = append(lines, ansi.Truncate("› Action: "+action, inner, "…"))
	} else {
		lines = append(lines, ansi.Truncate("  Action: "+action, inner, "…"))
	}
	return lines
}

func renderOrchestrator(m *tuiModel, width int) string {
	p := m.orchestratorPicker
	clean := func(text string) string { return sanitizeAndTruncateLine(text, max(10, width-6)) }
	switch p.editing {
	case orchestratorEditModel:
		if p.picker != nil {
			return p.picker.render("Orchestrator · "+orchestratorRoleName(p.row)+" · Model", width, m.modelVisibleRows())
		}
	case orchestratorEditEffort:
		current := ""
		if role := p.role(); role != nil {
			current = role.Effort
		}
		return renderEffortSlider("Orchestrator · "+orchestratorRoleName(p.row)+" · Effort", current, p.effort, true, width)
	}
	heading := "Orchestrator"
	if p.draft.Enabled {
		heading += " · Enabled"
	}
	lines := []string{styleTextPrimary().Bold(true).Render(clean(heading))}
	if p.editing == orchestratorEditText {
		lines = append(lines, "")
		lines = append(lines, styleTextPrimary().Bold(true).Render(clean(orchestratorRoleName(p.row)+" · "+orchestratorFieldName(p.field))))
		lines = append(lines, clean("› "+p.text))
		if p.err != "" {
			lines = append(lines, styleTextMuted().Render(clean(p.err)))
		}
		lines = append(lines, styleTextMuted().Render(clean("Enter save · Esc cancel · Empty resets")))
		return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
	}
	lines = append(lines, "")
	lines = append(lines, renderOrchestratorPanel(p, width)...)
	if width >= orchestratorWideWidth {
		lines = append(lines, styleTextMuted().Render(clean("dim values inherit the session or project default")))
	}
	lines = append(lines, styleTextMuted().Render(clean("↑↓ row · ←→ field · Enter edit · R reset · Ctrl+S save · Esc cancel")))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}
