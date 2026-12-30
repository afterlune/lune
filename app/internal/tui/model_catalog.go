package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/extensions/subagent"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

// Each picker owns a snapshot. A background refresh never changes what Enter selects.
type ActiveModelPicker struct {
	Items                 []core.ModelOption
	groups                []providerGroup
	current               string
	provider, row         int
	providerTop, modelTop int
	inModels              bool
	query                 string

	// Inline continuous budget sliders (enabled for /model, disabled for /orchestrator sub-picker).
	withBudget     bool
	focus          int // 0=models, 1=context, 2=output, 3=compact
	budgetTouched  bool
	previewProfile string
	editingCustom  bool
	customText     string
	budgetErr      string

	initialContext   *int64
	initialMaxOutput *int64
	initialCompact   *bool
	initialThreshold *float64
	defaultThreshold float64

	contextWindow        *int64
	maxOutputTokens      *int64
	autoCompact          *bool
	autoCompactThreshold *float64
}

type providerGroup struct {
	name   string
	models []core.ModelOption
	labels []string
}

func internalProfile(id string) bool {
	return strings.HasPrefix(id, "chatgpt:") || strings.HasPrefix(id, "openrouter:") || strings.HasPrefix(id, "discovered:")
}

func providerLabel(provider string) string {
	kind, _, _ := strings.Cut(provider, ":")
	switch strings.ToLower(kind) {
	case "chatgpt", "chatgpt_plan":
		return "ChatGPT"
	case "openrouter", "openrouter_balance":
		return "OpenRouter"
	}
	return terminaltext.Sanitize(provider)
}

func modelPickerLabel(p core.ModelOption) string {
	label := cleanModelName(p.DisplayName, p.Model, p.Provider)
	if label == "" && !internalProfile(p.Profile) {
		label = terminaltext.Sanitize(p.Profile)
	}
	if label == "" {
		return "Unavailable model"
	}
	return label
}

func cleanModelName(display, id, provider string) string {
	label := strings.TrimSpace(display)
trimMetadata:
	for {
		prefix, rest, found := strings.Cut(label, " · ")
		if !found {
			break
		}
		switch strings.ToLower(prefix) {
		case "chatgpt plan", "openrouter balance", "signed out", "chatgpt_plan", "openrouter_balance", strings.ToLower(provider):
			label = strings.TrimSpace(rest)
		default:
			label = prefix
			break trimMetadata
		}
	}
	if label == "" || internalProfile(label) || strings.Contains(strings.ToLower(label), "fingerprint") {
		label = id
	}
	if internalProfile(label) {
		return ""
	}
	return terminaltext.Sanitize(label)
}

func profileName(profiles []core.ModelOption, id string) string {
	for _, p := range profiles {
		if p.Profile == id {
			return modelPickerLabel(p)
		}
	}
	return "Unavailable model"
}

func newModelPicker(profiles []core.ModelOption, current string) *ActiveModelPicker {
	p := &ActiveModelPicker{Items: profiles, current: current}
	groups := map[string]int{}
	counts := map[string]int{}
	for _, profile := range profiles {
		i, found := groups[profile.Provider]
		if !found {
			i = len(p.groups)
			groups[profile.Provider] = i
			name := providerLabel(profile.Provider)
			counts[name]++
			p.groups = append(p.groups, providerGroup{name: name})
		}
		group := &p.groups[i]
		if profile.Profile == current {
			p.provider = i
		}
		group.models = append(group.models, profile)
	}
	nums := map[string]int{}
	for i := range p.groups {
		group := &p.groups[i]
		if counts[group.name] > 1 {
			nums[group.name]++
			group.name = fmt.Sprintf("%s %d", group.name, nums[group.name])
		}
		sort.SliceStable(group.models, func(i, j int) bool {
			a, b := group.models[i].CatalogOrder, group.models[j].CatalogOrder
			return a > 0 && (b == 0 || a < b)
		})
		seen := map[string]int{}
		for _, item := range group.models {
			label := modelPickerLabel(item)
			seen[label]++
			if seen[label] > 1 {
				label = fmt.Sprintf("%s (%d)", label, seen[label])
			}
			group.labels = append(group.labels, label)
		}
	}
	if len(p.groups) == 1 {
		p.openProvider()
	}
	return p
}

func (p *ActiveModelPicker) rows() []int {
	var rows []int
	if !p.inModels {
		for i := range p.groups {
			rows = append(rows, i)
		}
		return rows
	}
	group := p.groups[p.provider]
	query := strings.ToLower(p.query)
	for i, label := range group.labels {
		if query == "" || strings.Contains(strings.ToLower(label), query) || strings.Contains(strings.ToLower(group.models[i].Model), query) {
			rows = append(rows, i)
		}
	}
	return rows
}

func newModelPickerWithBudget(profiles []core.ModelOption, current string, currentBudget core.SessionSettings, defaults core.ContextDefaults) *ActiveModelPicker {
	p := newModelPicker(profiles, current)
	p.withBudget = true
	p.initialContext = cloneInt64Ptr(currentBudget.ContextWindow)
	p.initialMaxOutput = cloneInt64Ptr(currentBudget.MaxOutputTokens)
	p.initialCompact = cloneBoolPtr(currentBudget.AutoCompact)
	p.initialThreshold = cloneFloat64Ptr(currentBudget.AutoCompactThreshold)
	p.defaultThreshold = defaults.AutoCompactThreshold
	if p.defaultThreshold <= 0 {
		p.defaultThreshold = 0.85
	}
	p.contextWindow = cloneInt64Ptr(currentBudget.ContextWindow)
	p.maxOutputTokens = cloneInt64Ptr(currentBudget.MaxOutputTokens)
	p.autoCompact = cloneBoolPtr(currentBudget.AutoCompact)
	p.autoCompactThreshold = cloneFloat64Ptr(currentBudget.AutoCompactThreshold)
	if p.inModels {
		p.syncBudgetPreview()
	}
	return p
}

func (p *ActiveModelPicker) highlightedOption() (core.ModelOption, bool) {
	if p == nil || p.provider < 0 || p.provider >= len(p.groups) {
		return core.ModelOption{}, false
	}
	rows := p.rows()
	if p.row < 0 || p.row >= len(rows) {
		return core.ModelOption{}, false
	}
	return p.groups[p.provider].models[rows[p.row]], true
}

func (p *ActiveModelPicker) syncBudgetPreview() {
	if !p.withBudget {
		return
	}
	opt, ok := p.highlightedOption()
	if !ok {
		return
	}
	if p.previewProfile == opt.Profile && p.budgetTouched {
		return
	}
	p.previewProfile = opt.Profile
	p.budgetTouched = false
	p.editingCustom = false
	p.customText = ""
	p.budgetErr = ""
	p.contextWindow = cloneInt64Ptr(p.initialContext)
	p.maxOutputTokens = cloneInt64Ptr(p.initialMaxOutput)
	p.autoCompact = cloneBoolPtr(p.initialCompact)
	p.autoCompactThreshold = cloneFloat64Ptr(p.initialThreshold)
}

func (p *ActiveModelPicker) sliderSpec(focus int) continuousSliderSpec {
	opt, _ := p.highlightedOption()
	switch focus {
	case 1:
		var cur int64
		if p.contextWindow != nil {
			cur = *p.contextWindow
		}
		return contextWindowSliderSpec(opt.ContextWindow, cur)
	case 2:
		var cur int64
		if p.maxOutputTokens != nil {
			cur = *p.maxOutputTokens
		}
		return outputWindowSliderSpec(opt.MaxOutputTokens, cur)
	default:
		return compactThresholdSliderSpec()
	}
}

func (p *ActiveModelPicker) sliderValue(focus int) int64 {
	switch focus {
	case 1:
		if p.contextWindow != nil {
			return *p.contextWindow
		}
		return 0
	case 2:
		if p.maxOutputTokens != nil {
			return *p.maxOutputTokens
		}
		return 0
	default:
		if p.autoCompact != nil && !*p.autoCompact {
			return 0
		}
		ratio := p.defaultThreshold
		if p.autoCompactThreshold != nil {
			ratio = *p.autoCompactThreshold
		}
		if ratio <= 0 {
			return 85
		}
		return int64(clamp(int(ratio*100+0.5), 1, 100))
	}
}

func (p *ActiveModelPicker) setSliderValue(focus int, v int64) {
	p.budgetTouched = true
	p.budgetErr = ""
	switch focus {
	case 1:
		if v <= 0 {
			p.contextWindow = nil
		} else {
			c := v
			p.contextWindow = &c
		}
	case 2:
		if v <= 0 {
			p.maxOutputTokens = nil
		} else {
			c := v
			p.maxOutputTokens = &c
		}
	case 3:
		if v <= 0 {
			off := false
			p.autoCompact = &off
			p.autoCompactThreshold = nil
		} else {
			on := true
			ratio := float64(clamp(int(v), 1, 100)) / 100.0
			p.autoCompact = &on
			p.autoCompactThreshold = &ratio
		}
	}
}

func (p *ActiveModelPicker) sliderEditInitialValue(focus int) string {
	v := p.sliderValue(focus)
	if v <= 0 {
		return ""
	}
	if focus == 3 {
		return fmt.Sprintf("%d", v)
	}
	return formatTokenCount(v)
}

func (p *ActiveModelPicker) commitCustomSlider() bool {
	raw := strings.TrimSpace(p.customText)
	if raw == "" || strings.EqualFold(raw, "auto") {
		p.setSliderValue(p.focus, 0)
		p.editingCustom = false
		p.customText = ""
		return true
	}
	if p.focus == 3 {
		if strings.EqualFold(raw, "off") {
			p.setSliderValue(3, 0)
			p.editingCustom = false
			p.customText = ""
			return true
		}
		pct, ok := parsePercent(raw)
		if !ok {
			p.budgetErr = "compaction must be 1-100% or off"
			return false
		}
		p.setSliderValue(3, int64(pct+0.5))
		p.editingCustom = false
		p.customText = ""
		return true
	}
	value, ok := parseTokenCount(raw)
	if !ok {
		p.budgetErr = "enter a positive token count like 128K, 1.5M, 512000, or auto"
		return false
	}
	p.setSliderValue(p.focus, value)
	p.editingCustom = false
	p.customText = ""
	return true
}

func (p *ActiveModelPicker) budgetSettings() core.SessionSettings {
	return core.SessionSettings{
		ContextWindow:        cloneInt64Ptr(p.contextWindow),
		MaxOutputTokens:      cloneInt64Ptr(p.maxOutputTokens),
		AutoCompact:          cloneBoolPtr(p.autoCompact),
		AutoCompactThreshold: cloneFloat64Ptr(p.autoCompactThreshold),
	}
}

func (p *ActiveModelPicker) openProvider() {
	p.inModels, p.query, p.row, p.focus, p.editingCustom = true, "", 0, 0, false
	p.modelTop = 0
	for i, item := range p.groups[p.provider].models {
		if item.Profile == p.current {
			p.row = i
			break
		}
	}
	p.syncBudgetPreview()
}

func (m *tuiModel) modelVisibleRows() int {
	if m.layoutReady {
		reserve := 6
		if m.modals.model != nil && m.modals.model.withBudget {
			reserve = 10
		}
		return max(1, min(8, m.overlayMaxRows-reserve))
	}
	return 8
}

// Keep each list's scroll position when navigating between providers and models.
func (p *ActiveModelPicker) windowStart(count, visible int) int {
	pos, top := p.provider, &p.providerTop
	if p.inModels {
		pos, top = p.row, &p.modelTop
	}
	*top = clamp(*top, max(0, pos-visible+1), min(pos, max(0, count-visible)))
	return *top
}

func (p *ActiveModelPicker) scroll(delta, visible int) {
	n := len(p.rows())
	if n == 0 {
		return
	}
	pos, top := &p.provider, &p.providerTop
	if p.inModels {
		pos, top = &p.row, &p.modelTop
	}
	*top = clamp(p.windowStart(n, visible)+delta, 0, max(0, n-visible))
	*pos = clamp(*pos+delta, 0, n-1)
}

func (p *ActiveModelPicker) key(key string, visible int) (string, bool) {
	if key == "space" {
		key = " "
	}
	if p.withBudget && p.inModels {
		if p.editingCustom {
			switch key {
			case "esc":
				p.editingCustom = false
				p.customText = ""
				p.budgetErr = ""
				return "", false
			case "backspace":
				if p.customText != "" {
					_, size := utf8.DecodeLastRuneInString(p.customText)
					p.customText = p.customText[:len(p.customText)-size]
				}
				return "", false
			case "ctrl+u":
				p.customText = ""
				p.budgetErr = ""
				return "", false
			case "tab":
				if p.commitCustomSlider() {
					p.focus = (p.focus + 1) % 4
				}
				return "", false
			case "shift+tab":
				if p.commitCustomSlider() {
					p.focus = (p.focus + 3) % 4
				}
				return "", false
			case "enter":
				p.commitCustomSlider()
				return "", false
			default:
				if utf8.RuneCountInString(key) == 1 && len(p.customText) < 16 {
					p.customText += key
					p.budgetErr = ""
				}
				return "", false
			}
		}
		if key == "tab" {
			p.focus = (p.focus + 1) % 4
			p.budgetErr = ""
			return "", false
		}
		if key == "shift+tab" {
			p.focus = (p.focus + 3) % 4
			p.budgetErr = ""
			return "", false
		}
		if p.focus >= 1 && p.focus <= 3 {
			spec := p.sliderSpec(p.focus)
			cur := p.sliderValue(p.focus)
			switch key {
			case "esc", "ctrl+c":
				return "", true
			case "up", "k":
				p.focus--
				p.budgetErr = ""
				return "", false
			case "down", "j":
				if p.focus < 3 {
					p.focus++
				} else {
					p.focus = 0
				}
				p.budgetErr = ""
				return "", false
			case "left", "h":
				p.setSliderValue(p.focus, sliderStepValue(spec, cur, -1, false))
				return "", false
			case "right", "l":
				p.setSliderValue(p.focus, sliderStepValue(spec, cur, 1, false))
				return "", false
			case "shift+left", "pgdown":
				p.setSliderValue(p.focus, sliderStepValue(spec, cur, -1, true))
				return "", false
			case "shift+right", "pgup":
				p.setSliderValue(p.focus, sliderStepValue(spec, cur, 1, true))
				return "", false
			case "0", "a":
				p.setSliderValue(p.focus, 0)
				return "", false
			case "e", "i":
				p.editingCustom = true
				p.customText = p.sliderEditInitialValue(p.focus)
				p.budgetErr = ""
				return "", false
			case "enter":
				if opt, ok := p.highlightedOption(); ok {
					return opt.Profile, false
				}
				return "", false
			default:
				if len(key) == 1 && ((key[0] >= '1' && key[0] <= '9') || key[0] == '.' || key[0] == 'o' || key[0] == 'O') {
					p.editingCustom = true
					p.customText = key
					p.budgetErr = ""
				}
				return "", false
			}
		}
	}
	rows := p.rows()
	start := p.windowStart(len(rows), visible)
	pos := &p.provider
	if p.inModels {
		pos = &p.row
	}
	switch key {
	case "esc", "ctrl+c":
		return "", true
	case "backspace":
		if p.query != "" {
			_, size := utf8.DecodeLastRuneInString(p.query)
			p.query = p.query[:len(p.query)-size]
			p.row = 0
			p.syncBudgetPreview()
			return "", false
		}
		fallthrough
	case "left":
		if !p.inModels || len(p.groups) == 1 {
			return "", true
		}
		p.inModels, p.query, p.focus = false, "", 0
	case "up", "ctrl+p", "down", "ctrl+n", "pgup", "pgdown", "home", "end":
		n := len(rows)
		if n == 0 {
			return "", false
		}
		switch key {
		case "up", "ctrl+p":
			*pos = (*pos - 1 + n) % n
		case "down", "ctrl+n":
			*pos = (*pos + 1) % n
		case "home":
			*pos = 0
		case "end":
			*pos = n - 1
		case "pgup":
			*pos = max(0, *pos-visible)
		case "pgdown":
			*pos = min(n-1, *pos+visible)
		}
		p.windowStart(n, visible)
		if p.inModels {
			p.syncBudgetPreview()
		}
	case "enter", "right":
		if !p.inModels {
			p.openProvider()
		} else if key == "enter" && p.row < len(rows) {
			return p.groups[p.provider].models[rows[p.row]].Profile, false
		}
	default:
		if p.query == "" && len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
			index := start + int(key[0]-'1')
			if index < len(rows) && int(key[0]-'0') <= visible {
				*pos = index
				if p.inModels {
					p.syncBudgetPreview()
				}
				return p.key("enter", visible)
			}
		} else if p.inModels && utf8.RuneCountInString(key) == 1 {
			p.query += key
			p.row = 0
			p.syncBudgetPreview()
		}
	}
	return "", false
}

func (p *ActiveModelPicker) render(heading string, width, visible int) string {
	group := p.groups[p.provider]
	pos := p.provider
	title := heading + " · Provider"
	hint := "↑↓ select · Enter open · Esc cancel"
	if p.inModels {
		pos = p.row
		title = heading + " · " + group.name
		switch {
		case p.withBudget && p.editingCustom:
			hint = "Exact value (e.g. 1.5M / 512000 / auto / 80%) · Enter set · Ctrl+U clear · Esc cancel"
		case p.withBudget && p.focus >= 1:
			hint = "←→ slide · Shift+←→ fast · e/click value exact · 0 Auto/Off · Tab next · Enter apply"
		case p.withBudget && len(p.groups) == 1:
			hint = "Type to search · Tab context/output · Enter select · Esc cancel"
		case p.withBudget:
			hint = "Type to search · Tab context/output · ← back · Enter select · Esc cancel"
		case len(p.groups) == 1:
			hint = "Type to search · Enter select · Esc cancel"
		default:
			hint = "Type to search · Enter select · ← back · Esc cancel"
		}
	}
	clean := func(s string) string { return sanitizeAndTruncateLine(s, max(8, width-6)) }
	lines := []string{styleTextPrimary().Bold(true).Render(clean(title))}
	rows := p.rows()
	if p.inModels {
		lines = append(lines, styleTextMuted().Render(clean(fmt.Sprintf("Search: %s  ·  %d models", p.query, len(rows)))))
	}
	if len(rows) == 0 {
		lines = append(lines, "  No matching models")
	}
	start := p.windowStart(len(rows), visible)
	for i := start; i < min(len(rows), start+visible); i++ {
		index := rows[i]
		var label string
		if p.inModels {
			label = group.labels[index]
			if w := group.models[index].ContextWindow; w > 0 {
				label += " · " + formatTokens(w)
			}
			if group.models[index].Profile == p.current {
				label += " · current"
			}
		} else {
			item := p.groups[index]
			label = fmt.Sprintf("%s  ·  %d models", item.name, len(item.models))
		}
		label = fmt.Sprintf("%d  %s", i-start+1, label)
		if i == pos && p.focus == 0 {
			lines = append(lines, styleSelectedRow().Render(clean("› "+label)))
		} else if i == pos {
			lines = append(lines, styleTextPrimary().Bold(true).Render(clean("› "+label)))
		} else {
			lines = append(lines, clean("  "+label))
		}
	}
	if p.inModels && p.withBudget {
		th := activeTheme()
		inner := max(20, width-4)
		trackWidth := clamp(inner-30, 8, 28)
		lines = append(lines, "")
		for _, item := range []struct {
			focus int
			name  string
		}{
			{1, "Context"},
			{2, "Output "},
			{3, "Compact"},
		} {
			focused := p.focus == item.focus
			spec := p.sliderSpec(item.focus)
			val := p.sliderValue(item.focus)
			track, valLabel := renderContinuousSlider(spec, val, focused, focused && p.editingCustom, p.customText, th.AccentBlue, trackWidth)
			marker := "  "
			nameStyled := styleTextMuted().Render(item.name)
			if focused {
				marker = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("› ")
				nameStyled = styleTextPrimary().Bold(true).Render(item.name)
			}
			lines = append(lines, marker+nameStyled+"  "+track+"  "+valLabel)
		}
		if p.budgetErr != "" {
			lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color(th.WarningAmber)).Render(clean(p.budgetErr)))
		}
	}
	if len(rows) > visible {
		hint = fmt.Sprintf("%d/%d · ", pos+1, len(rows)) + hint
	}
	lines = append(lines, styleTextMuted().Render(clean(hint)))
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}

type catalogRefreshedMsg struct{ err error }

func (m *tuiModel) checkAvailableModels() bool {
	if m.client == nil {
		return true
	}
	if o := m.orchestrator; o.Enabled {
		for _, role := range []subagent.RoleModel{o.Planning, o.Execution, o.Subagent} {
			if !m.profileExists(role.Profile) {
				m.addSystemEntry("A selected model is unavailable. Choose another in /orchestrator.")
				return false
			}
		}
	} else if id := m.activeProfile(); id != "" && !m.profileExists(id) {
		m.addSystemEntry("The selected model is unavailable. Choose another in /model.")
		return false
	}
	return true
}
