package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/subagent"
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

func (p *ActiveModelPicker) openProvider() {
	p.inModels, p.query, p.row = true, "", 0
	p.modelTop = 0
	for i, item := range p.groups[p.provider].models {
		if item.Profile == p.current {
			p.row = i
			break
		}
	}
}

func (m *tuiModel) modelVisibleRows() int {
	if m.layoutReady {
		return max(1, min(8, m.overlayMaxRows-6))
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
			return "", false
		}
		fallthrough
	case "left":
		if !p.inModels {
			return "", true
		}
		p.inModels, p.query = false, ""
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
				return p.key("enter", visible)
			}
		} else if p.inModels && utf8.RuneCountInString(key) == 1 {
			p.query += key
			p.row = 0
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
		hint = "Type to search · Enter select · ← back · Esc cancel"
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
		if i == pos {
			lines = append(lines, styleSelectedRow().Render(clean("› "+label)))
		} else {
			lines = append(lines, clean("  "+label))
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
	} else if id := m.activeProfile(); internalProfile(id) && !m.profileExists(id) {
		m.addSystemEntry("The selected model is unavailable. Choose another in /model.")
		return false
	}
	return true
}
