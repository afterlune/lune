package tui

import (
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

type sliderDragState struct {
	id       string
	colStart int
	colEnd   int // exclusive
}

func (d *sliderDragState) ratio(x int) float64 {
	if d == nil || d.colEnd-d.colStart <= 1 {
		return 0
	}
	return max(0, min(1, float64(x-d.colStart)/float64(d.colEnd-d.colStart-1)))
}

// overlayGeometry returns the rendered overlay string, its starting Y row on
// screen, and its height in terminal rows, computed from the exact same prefix
// sections as View().
func (m *tuiModel) overlayGeometry() (plainLines []string, startY int, height int) {
	contentWidth := max(20, m.width-4)
	overlay, h := m.overlaySection(contentWidth)
	if overlay == "" || h <= 0 {
		return nil, 0, 0
	}
	y := 0
	y += strings.Count(m.renderViewportWithSelection(), "\n") + 1
	if band := renderQueuedBand(m, contentWidth); band != "" {
		y += strings.Count(band, "\n") + 1
	}
	if m.activePlanReview != nil {
		y++ // permanent gap line above plan review
	}
	stripped := ansi.Strip(overlay)
	return strings.Split(stripped, "\n"), y, h
}

func isTrackRune(r rune) bool {
	return r == '━' || r == '─' || r == '●' || r == '○'
}

// findTrackSpan returns the terminal display column span [start, end) of the
// horizontal slider track runes on one ANSI-stripped line.
func findTrackSpan(line string) (int, int, bool) {
	col := 0
	start := -1
	end := -1
	for _, r := range line {
		rw := lipgloss.Width(string(r))
		if isTrackRune(r) {
			if start < 0 {
				start = col
			}
			end = col + rw
		}
		col += rw
	}
	if start < 0 || end <= start {
		return 0, 0, false
	}
	return start, end, true
}

// findLabeledTrackSpan spans from the first circle marker (●/○) to the last
// token of a labeled track on one line (covering labels like "● auto ── ○ dark ── ○ light").
func findLabeledTrackSpan(line string) (int, int, bool) {
	col := 0
	start := -1
	for _, r := range line {
		if r == '●' || r == '○' {
			start = col
			break
		}
		col += lipgloss.Width(string(r))
	}
	if start < 0 {
		return 0, 0, false
	}
	// End at the last non-space, non-border rune on the line.
	end := lipgloss.Width(strings.TrimRight(line, " │"))
	if end <= start {
		return 0, 0, false
	}
	return start, end, true
}

func findSubstringSpan(line, needle string) (int, int, bool) {
	idx := strings.Index(line, needle)
	if idx < 0 {
		return 0, 0, false
	}
	start := lipgloss.Width(line[:idx])
	end := start + lipgloss.Width(needle)
	return start, end, true
}

func (m *tuiModel) applySliderAtRatio(id string, ratio float64) bool {
	ratio = max(0, min(1, ratio))
	switch id {
	case "effort":
		if m.effortPicker == nil {
			return false
		}
		count := len(reasoningEffortOptions()) + 1 // Auto + 7 levels
		idx := int(math.Round(ratio*float64(count-1))) - 1
		m.effortPicker.Selected = clamp(idx, -1, count-2)
		m.updateLayout()
		return true

	case "orch:effort":
		p := m.orchestratorPicker
		if p == nil || p.editing != orchestratorEditEffort {
			return false
		}
		count := len(reasoningEffortOptions()) + 1
		idx := int(math.Round(ratio*float64(count-1))) - 1
		p.effort = clamp(idx, -1, count-2)
		m.updateLayout()
		return true

	case "orch:text":
		p := m.orchestratorPicker
		if p == nil || p.editing != orchestratorEditText {
			return false
		}
		spec, ok := p.textSliderSpec()
		if !ok {
			return false
		}
		p.setTextSliderValue(sliderValueFromPos(spec, ratio))
		m.updateLayout()
		return true

	case "theme":
		p := m.modals.theme
		if p == nil {
			return false
		}
		idx := clamp(int(math.Round(ratio*float64(len(themeModes)-1))), 0, len(themeModes)-1)
		if idx != p.Selected {
			p.Selected = idx
			m.previewThemeMode(themeModes[idx])
		}
		return true

	case "perm:normal", "perm:plan":
		p := m.modals.permission
		if p == nil {
			return false
		}
		wantPlan := id == "perm:plan"
		if p.Plan != wantPlan {
			p.Plan = wantPlan
			p.Selected, p.Other = p.Other, p.Selected
		}
		idx := clamp(int(math.Round(ratio*float64(len(permissionModes)-1))), 0, len(permissionModes)-1)
		p.Selected = idx
		m.updateLayout()
		return true

	case "export:format":
		p := m.modals.export
		if p == nil {
			return false
		}
		p.editingPath = false
		p.formatIndex = clamp(int(math.Round(ratio*float64(len(exportFormatOptions)-1))), 0, len(exportFormatOptions)-1)
		m.updateLayout()
		return true

	case "model:context", "model:output", "model:compact":
		p := m.modals.model
		if p == nil || !p.withBudget || !p.inModels {
			return false
		}
		focus := 1
		if id == "model:output" {
			focus = 2
		} else if id == "model:compact" {
			focus = 3
		}
		p.focus = focus
		p.editingCustom = false
		spec := p.sliderSpec(focus)
		p.setSliderValue(focus, sliderValueFromPos(spec, ratio))
		m.updateLayout()
		return true

	case "goal:budget":
		p := m.modals.goal
		if p == nil || (m.run.goal == nil && m.planMode) {
			return false
		}
		if m.run.goal == nil {
			p.focus = 1
		}
		p.editingBudgetRaw = false
		spec := goalBudgetSliderSpec(p.budgetTokens)
		p.budgetTokens = sliderValueFromPos(spec, ratio)
		p.notice = ""
		m.updateLayout()
		return true
	}
	return false
}

func (m *tuiModel) stepSliderByWheel(id string, delta int) bool {
	if delta == 0 {
		return false
	}
	// Wheel up (delta < 0) increases slider value; wheel down decreases.
	step := -delta
	switch id {
	case "effort":
		if m.effortPicker == nil {
			return false
		}
		m.effortPicker.Selected = clamp(m.effortPicker.Selected+step, -1, len(reasoningEffortOptions())-1)
		m.updateLayout()
		return true
	case "theme":
		p := m.modals.theme
		if p == nil {
			return false
		}
		next := clamp(p.Selected+step, 0, len(themeModes)-1)
		if next != p.Selected {
			p.Selected = next
			m.previewThemeMode(themeModes[next])
		}
		return true
	case "perm:normal", "perm:plan":
		p := m.modals.permission
		if p == nil {
			return false
		}
		wantPlan := id == "perm:plan"
		if p.Plan != wantPlan {
			p.Plan = wantPlan
			p.Selected, p.Other = p.Other, p.Selected
		}
		p.Selected = clamp(p.Selected+step, 0, len(permissionModes)-1)
		m.updateLayout()
		return true
	case "export:format":
		p := m.modals.export
		if p == nil {
			return false
		}
		p.formatIndex = clamp(p.formatIndex+step, 0, len(exportFormatOptions)-1)
		m.updateLayout()
		return true
	case "model:context", "model:output", "model:compact":
		p := m.modals.model
		if p == nil || !p.withBudget {
			return false
		}
		focus := 1
		if id == "model:output" {
			focus = 2
		} else if id == "model:compact" {
			focus = 3
		}
		p.focus = focus
		spec := p.sliderSpec(focus)
		p.setSliderValue(focus, sliderStepValue(spec, p.sliderValue(focus), step, false))
		m.updateLayout()
		return true
	case "goal:budget":
		p := m.modals.goal
		if p == nil {
			return false
		}
		spec := goalBudgetSliderSpec(p.budgetTokens)
		p.budgetTokens = sliderStepValue(spec, p.budgetTokens, step, false)
		m.updateLayout()
		return true
	case "orch:effort":
		p := m.orchestratorPicker
		if p == nil || p.editing != orchestratorEditEffort {
			return false
		}
		p.effort = clamp(p.effort+step, -1, len(reasoningEffortOptions())-1)
		m.updateLayout()
		return true
	case "orch:text":
		p := m.orchestratorPicker
		if p == nil || p.editing != orchestratorEditText {
			return false
		}
		spec, ok := p.textSliderSpec()
		if !ok {
			return false
		}
		p.setTextSliderValue(sliderStepValue(spec, p.textSliderValue(), step, false))
		m.updateLayout()
		return true
	}
	return false
}

// sliderRegionOnRow identifies a clickable/draggable slider on one overlay line.
func (m *tuiModel) sliderRegionOnRow(line string) *sliderDragState {
	active := m.modals.active()
	switch {
	case active == modalTheme:
		if s, e, ok := findLabeledTrackSpan(line); ok {
			return &sliderDragState{id: "theme", colStart: s, colEnd: e}
		}
	case active == modalPermission:
		if strings.Contains(line, "Normal") {
			if s, e, ok := findLabeledTrackSpan(line); ok {
				return &sliderDragState{id: "perm:normal", colStart: s, colEnd: e}
			}
		}
		if strings.Contains(line, "Plan") {
			if s, e, ok := findLabeledTrackSpan(line); ok {
				return &sliderDragState{id: "perm:plan", colStart: s, colEnd: e}
			}
		}
	case active == modalExport:
		if s, e, ok := findLabeledTrackSpan(line); ok {
			return &sliderDragState{id: "export:format", colStart: s, colEnd: e}
		}
	case active == modalModel && m.modals.model != nil && m.modals.model.withBudget && m.modals.model.inModels:
		switch {
		case strings.Contains(line, "Context"):
			if s, e, ok := findTrackSpan(line); ok {
				return &sliderDragState{id: "model:context", colStart: s, colEnd: e}
			}
		case strings.Contains(line, "Output"):
			if s, e, ok := findTrackSpan(line); ok {
				return &sliderDragState{id: "model:output", colStart: s, colEnd: e}
			}
		case strings.Contains(line, "Compact"):
			if s, e, ok := findTrackSpan(line); ok {
				return &sliderDragState{id: "model:compact", colStart: s, colEnd: e}
			}
		}
	case active == modalGoal && m.modals.goal != nil:
		if s, e, ok := findTrackSpan(line); ok {
			return &sliderDragState{id: "goal:budget", colStart: s, colEnd: e}
		}
	case active == modalNone && m.activeCardKind() == cardEffort:
		if s, e, ok := findTrackSpan(line); ok {
			return &sliderDragState{id: "effort", colStart: s, colEnd: e}
		}
	case active == modalNone && m.activeCardKind() == cardOrchestrator && m.orchestratorPicker != nil:
		if m.orchestratorPicker.editing == orchestratorEditEffort {
			if s, e, ok := findTrackSpan(line); ok {
				return &sliderDragState{id: "orch:effort", colStart: s, colEnd: e}
			}
		}
		if m.orchestratorPicker.editing == orchestratorEditText {
			if s, e, ok := findTrackSpan(line); ok {
				return &sliderDragState{id: "orch:text", colStart: s, colEnd: e}
			}
		}
	}
	return nil
}

func (m *tuiModel) beginSliderExactInput(id string) bool {
	switch id {
	case "model:context", "model:output", "model:compact":
		p := m.modals.model
		if p == nil || !p.withBudget || !p.inModels {
			return false
		}
		focus := 1
		if id == "model:output" {
			focus = 2
		} else if id == "model:compact" {
			focus = 3
		}
		if !(p.focus == focus && p.editingCustom) {
			p.focus = focus
			p.editingCustom = true
			p.customText = p.sliderEditInitialValue(focus)
			p.budgetErr = ""
			m.updateLayout()
		}
		return true
	case "goal:budget":
		p := m.modals.goal
		if p == nil || (m.run.goal == nil && m.planMode) {
			return false
		}
		if m.run.goal == nil {
			p.focus = 1
		}
		if !p.editingBudgetRaw {
			p.editingBudgetRaw = true
			p.budgetInput = p.budgetEditInitialValue()
			p.notice = ""
			m.updateLayout()
		}
		return true
	case "orch:text":
		return m.orchestratorPicker != nil && m.orchestratorPicker.editing == orchestratorEditText
	}
	return false
}

func (m *tuiModel) focusSliderRow(id string) bool {
	switch id {
	case "model:context", "model:output", "model:compact":
		p := m.modals.model
		if p == nil || !p.withBudget || !p.inModels {
			return false
		}
		focus := 1
		if id == "model:output" {
			focus = 2
		} else if id == "model:compact" {
			focus = 3
		}
		p.focus = focus
		p.editingCustom = false
		p.budgetErr = ""
		m.updateLayout()
		return true
	case "goal:budget":
		p := m.modals.goal
		if p == nil || m.run.goal != nil || m.planMode {
			return false
		}
		p.focus = 1
		p.editingBudgetRaw = false
		p.notice = ""
		m.updateLayout()
		return true
	}
	return false
}

// handleOverlayMouseClick handles left clicks inside any active modal, task card,
// or autocomplete popup. It returns (handled, cmd).
func (m *tuiModel) handleOverlayMouseClick(msg tea.MouseClickMsg) (bool, tea.Cmd) {
	lines, startY, height := m.overlayGeometry()
	if height <= 0 || msg.Y < startY || msg.Y >= startY+height {
		return false, nil
	}
	row := msg.Y - startY
	if row < 0 || row >= len(lines) {
		return true, nil
	}
	line := lines[row]

	// 1. Slider hit (starts drag + jumps immediately, click value box for exact input, click label to focus).
	if drag := m.sliderRegionOnRow(line); drag != nil {
		if msg.X >= drag.colStart-1 && msg.X <= drag.colEnd+1 {
			m.input.draggingSlider = drag
			m.applySliderAtRatio(drag.id, drag.ratio(msg.X))
			return true, nil
		}
		if msg.X > drag.colEnd+1 && m.beginSliderExactInput(drag.id) {
			return true, nil
		}
		if msg.X < drag.colStart-1 && m.focusSliderRow(drag.id) {
			return true, nil
		}
	}

	active := m.modals.active()
	switch active {
	case modalRecoveryPicker:
		for i, opt := range recoveryModes {
			if strings.Contains(line, recoveryRow(i, opt.name)) {
				m.modals.recovery.selected = i
				m.updateLayout()
				break
			}
		}
		return true, nil
	case modalShortcuts:
		m.modals.shortcuts = false
		m.updateLayout()
		return true, nil

	case modalInspector:
		if m.modals.inspector == nil {
			return true, nil
		}
		if s, e, ok := findSubstringSpan(line, "Status"); ok && msg.X >= s && msg.X < e {
			m.modals.inspector.tab = 0
			m.modals.inspector.scroll = 0
			m.updateLayout()
			return true, nil
		}
		if s, e, ok := findSubstringSpan(line, "Context"); ok && msg.X >= s && msg.X < e {
			m.modals.inspector.tab = 1
			m.modals.inspector.scroll = 0
			m.updateLayout()
			return true, nil
		}
		return true, nil

	case modalSessions:
		s := &m.modals.sessions
		if !s.open {
			return true, nil
		}
		if !s.deleteMode && !s.confirmDelete {
			if c1, c2, ok := findSubstringSpan(line, "Current"); ok && msg.X >= c1 && msg.X < c2 && s.all {
				return true, m.switchSessionScope()
			}
			if c1, c2, ok := findSubstringSpan(line, "All"); ok && msg.X >= c1 && msg.X < c2 && !s.all {
				return true, m.switchSessionScope()
			}
		}
		listStart := 4 // border + pad + header + blank/search
		if height < 9 {
			listStart = 2
		}
		rows := min(8, max(0, height-listStart-2))
		start := max(0, s.index-rows+1)
		if row >= listStart && row < listStart+rows {
			idx := start + (row - listStart)
			if idx >= 0 && idx < len(s.filtered) {
				if s.index == idx {
					_, cmd := m.handleSessionsModalKeyPress(tea.KeyPressMsg{Code: tea.KeyEnter}, "enter")
					return true, cmd
				}
				s.index = idx
				m.updateLayout()
			}
		}
		return true, nil

	case modalHelp:
		p := m.modals.help
		if p == nil || len(p.items) == 0 {
			return true, nil
		}
		listStart := 5 // border + pad + header + search + blank
		if row >= listStart {
			idx := p.scroll + (row - listStart)
			if idx >= 0 && idx < len(p.items) {
				p.selected = idx
				chosen := p.items[idx].Name
				m.modals.help = nil
				m.updateLayout()
				_, cmd := m.handleSlashCommand(chosen)
				return true, cmd
			}
		}
		return true, nil

	case modalModel:
		p := m.modals.model
		if p == nil {
			return true, nil
		}
		p.focus = 0
		rows := p.rows()
		vis := m.modelVisibleRows()
		start := p.windowStart(len(rows), vis)
		listStart := 3 // border + pad + title
		if p.inModels {
			listStart = 4 // + search line
		}
		if row >= listStart && row < listStart+min(vis, len(rows)) {
			idx := start + (row - listStart)
			if idx >= 0 && idx < len(rows) {
				pos := &p.provider
				if p.inModels {
					pos = &p.row
				}
				if *pos == idx {
					_, cmd := m.handleProfilePickerKeyPress("enter")
					return true, cmd
				}
				*pos = idx
				if p.inModels {
					p.syncBudgetPreview()
				}
				m.updateLayout()
			}
		}
		return true, nil

	case modalMCPPicker:
		p := m.modals.mcp.picker
		if p == nil {
			return true, nil
		}
		count := p.itemCount()
		vis := 8
		start := 0
		if p.Selected >= vis {
			start = p.Selected - vis + 1
		}
		listStart := 3 // border + pad + title
		if row >= listStart && row < listStart+min(vis, count) {
			idx := start + (row - listStart)
			if idx >= 0 && idx < count {
				if p.Selected == idx {
					_, cmd := m.handleMCPServerPickerKeyPress("enter")
					return true, cmd
				}
				p.Selected = idx
				p.Notice = ""
				m.updateLayout()
			}
		}
		return true, nil

	case modalProcess:
		p := &m.modals.process
		if !p.open || p.viewingLogs {
			return true, nil
		}
		vis := 8
		start := 0
		if p.selected >= vis {
			start = p.selected - vis + 1
		}
		listStart := 3
		if row >= listStart && row < listStart+min(vis, len(p.items)) {
			idx := start + (row - listStart)
			if idx >= 0 && idx < len(p.items) {
				if p.selected == idx {
					_, cmd := m.handleProcessPickerKeyPress("enter")
					return true, cmd
				}
				p.selected = idx
				p.notice = ""
				m.updateLayout()
			}
		}
		return true, nil

	case modalQueue:
		p := m.modals.queue
		if p == nil {
			return true, nil
		}
		n := len(m.run.queuedTurns)
		listStart := 3
		if row >= listStart && row < listStart+min(8, n) {
			idx := row - listStart
			if idx >= 0 && idx < n {
				if p.selected == idx {
					_, cmd := m.handleQueueModalKeyPress("enter")
					return true, cmd
				}
				p.selected = idx
				m.updateLayout()
			}
		}
		return true, nil

	case modalRewind:
		p := m.modals.rewind
		if p == nil || p.confirm {
			return true, nil
		}
		rows := m.rewindRows()
		start := max(0, min(p.selected-rows/2, len(p.matches)-rows))
		listStart := 4
		if row >= listStart && row < listStart+min(rows, len(p.matches)) {
			idx := start + (row - listStart)
			if idx >= 0 && idx < len(p.matches) {
				if p.selected == idx {
					_, cmd := m.handleRewindKey(tea.KeyPressMsg{Code: tea.KeyEnter})
					return true, cmd
				}
				p.selected = idx
				m.updateLayout()
			}
		}
		return true, nil

	case modalDiff:
		if len(m.modals.diff.files) > 1 && row == 3 {
			for i, f := range m.modals.diff.files {
				if s, e, ok := findSubstringSpan(line, f.Path); ok && msg.X >= s && msg.X < e {
					m.modals.diff.fileIndex = i
					m.modals.diff.scrollY = 0
					m.updateLayout()
					return true, nil
				}
			}
		}
		return true, nil

	case modalMemory:
		if m.modals.memory != nil && row >= 2 {
			_, cmd := m.handleMemoryModalKeyPress("enter")
			return true, cmd
		}
		return true, nil

	case modalNone:
		// Autocomplete popup: 1-click executes command or inserts @file!
		if m.activeCardKind() == cardNone && m.input.autocompleteOpen && len(m.input.autocompleteItems) > 0 {
			total := len(m.input.autocompleteItems)
			visible := min(total, maxVisibleAutocomplete)
			if m.layoutReady {
				visible = min(visible, m.overlayMaxRows)
			}
			startIdx := 0
			if total > visible {
				startIdx = m.input.autocompleteIndex - visible/2
				if startIdx < 0 {
					startIdx = 0
				}
				if startIdx+visible > total {
					startIdx = total - visible
				}
			}
			if row >= 0 && row < visible {
				idx := startIdx + row
				if idx >= 0 && idx < total {
					m.input.autocompleteIndex = idx
					_, cmd := m.handleKeyPress(tea.KeyPressMsg{Code: tea.KeyEnter})
					return true, cmd
				}
			}
			return true, nil
		}
		// Approval / PlanReview / ToolRecovery click on numbered option rows.
		switch m.activeCardKind() {
		case cardApproval:
			for _, prefix := range []struct {
				text string
				idx  int
			}{
				{"1. ", 0}, {"2. ", 1}, {"3. ", 2},
			} {
				if strings.Contains(line, prefix.text) {
					m.activeApproval.Selected = prefix.idx
					_, cmd := m.resolveActiveApproval()
					return true, cmd
				}
			}
		case cardPlanReview:
			for _, prefix := range []struct {
				text string
				idx  int
			}{
				{"1. ", 0}, {"2. ", 1}, {"3. ", 2},
			} {
				if strings.Contains(line, prefix.text) {
					m.activePlanReview.Selected = prefix.idx
					_, cmd := m.resolveActivePlanReview()
					return true, cmd
				}
			}
		case cardQuestion:
			if m.activeQuestion != nil && len(m.activeQuestion.Request.Questions) > 0 {
				q := m.activeQuestion.Request.Questions[m.activeQuestion.CurrentIndex]
				draft := m.activeQuestion.currentDraft()
				for i := range q.Options {
					if strings.Contains(line, string(rune('1'+i))+". ") && i < 9 {
						draft.Selected = i
						m.updateLayout()
						return true, nil
					}
				}
			}
		}
		return true, nil
	}
	return true, nil
}

// handleOverlayMouseWheel nudges a hovered slider or scrolls an active overlay/autocomplete list.
func (m *tuiModel) handleOverlayMouseWheel(event tea.MouseWheelMsg, delta int) bool {
	if delta == 0 {
		return false
	}
	lines, startY, height := m.overlayGeometry()
	if height > 0 && event.Y >= startY && event.Y < startY+height {
		row := event.Y - startY
		if row >= 0 && row < len(lines) {
			if drag := m.sliderRegionOnRow(lines[row]); drag != nil {
				if m.stepSliderByWheel(drag.id, delta) {
					return true
				}
			}
		}
	}
	if m.modals.active() == modalNone && m.activeCardKind() == cardNone && m.input.autocompleteOpen && len(m.input.autocompleteItems) > 0 {
		n := len(m.input.autocompleteItems)
		m.input.autocompleteIndex = clamp(m.input.autocompleteIndex+delta, 0, n-1)
		m.updateLayout()
		return true
	}
	if p := m.modals.recovery; p != nil {
		p.selected = clamp(p.selected+delta, 0, len(recoveryModes)-1)
		m.updateLayout()
		return true
	}
	if m.modals.active() == modalSessions && m.modals.sessions.open && len(m.modals.sessions.filtered) > 0 {
		m.modals.sessions.index = clamp(m.modals.sessions.index+delta, 0, len(m.modals.sessions.filtered)-1)
		m.updateLayout()
		return true
	}
	if m.modals.active() == modalRewind && m.modals.rewind != nil && !m.modals.rewind.confirm && len(m.modals.rewind.matches) > 0 {
		m.modals.rewind.selected = clamp(m.modals.rewind.selected+delta, 0, len(m.modals.rewind.matches)-1)
		m.updateLayout()
		return true
	}
	if m.modals.active() == modalMCPPicker && m.modals.mcp.picker != nil {
		if n := m.modals.mcp.picker.itemCount(); n > 0 {
			m.modals.mcp.picker.Selected = clamp(m.modals.mcp.picker.Selected+delta, 0, n-1)
			m.updateLayout()
		}
		return true
	}
	if m.modals.active() == modalQueue && m.modals.queue != nil && len(m.run.queuedTurns) > 0 {
		m.modals.queue.selected = clamp(m.modals.queue.selected+delta, 0, len(m.run.queuedTurns)-1)
		m.updateLayout()
		return true
	}
	if m.modals.active() == modalDiff && m.modals.diff.open {
		file := m.modals.diff.files[clamp(m.modals.diff.fileIndex, 0, len(m.modals.diff.files)-1)]
		maxScroll := max(0, len(file.Lines)-m.diffModalVisibleLines())
		m.modals.diff.scrollY = clamp(m.modals.diff.scrollY+delta, 0, maxScroll)
		m.updateLayout()
		return true
	}
	if m.modals.active() == modalToolPager && m.modals.toolPager.open {
		m.modals.toolPager.scrollY = max(0, m.modals.toolPager.scrollY+delta)
		m.updateLayout()
		return true
	}
	if m.handleModalMouseWheel(delta) {
		return true
	}
	_ = time.Now
	return false
}
