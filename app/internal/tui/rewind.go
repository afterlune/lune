package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/rewind"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

type rewindPicker struct {
	history          rewind.History
	query            string
	matches          []int
	selected, scroll int
	confirm          bool
	preview          []string
	previewWidth     int
}

func (p *rewindPicker) search(query string) {
	p.query = query
	p.matches = p.matches[:0]
	p.selected, p.scroll = 0, 0
	needle := strings.ToLower(query)
	for i := len(p.history.Turns) - 1; i >= 0; i-- {
		if needle == "" || strings.Contains(strings.ToLower(p.history.Turns[i].Text), needle) || (needle[0] == '#' && fmt.Sprintf("#%d", i+1) == needle) {
			p.matches = append(p.matches, i)
		}
	}
}

func (m *tuiModel) handleRewindCommand(parts []string) (tea.Model, tea.Cmd) {
	if m.taskBusy() {
		m.addSystemEntry("Cannot rewind while a task is running.")
		return m, nil
	}
	if m.client == nil {
		m.addSystemEntry("Core client unavailable.")
		return m, nil
	}
	cmd, err := rewind.Parse(parts[1:])
	if err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	saved, err := m.client.GetSession(context.Background(), m.sessionID)
	if err != nil {
		m.addSystemEntry("Cannot load history: " + err.Error())
		return m, nil
	}
	h, err := rewind.Read(saved.History)
	if err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	total := len(h.Turns)
	if total == 0 {
		m.addSystemEntry("No turns to rewind")
		return m, nil
	}
	if cmd.List {
		m.rewindPreview = rewind.Preview{}
		p := &rewindPicker{history: h}
		p.search("")
		m.modals.open()
		m.modals.rewind = p
		m.input.autocompleteOpen = false
		m.updateLayout()
		return m, nil
	}
	if err := m.rewindPreview.Check(m.sessionID, h, cmd); err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	index, err := cmd.Index(total)
	if err != nil {
		m.addSystemEntry(err.Error())
		return m, nil
	}
	if cmd.Preview {
		var b strings.Builder
		fmt.Fprintf(&b, "Rewind Preview · %d turn(s)\n", total-index)
		for i := index; i < total; i++ {
			fmt.Fprintf(&b, "#%d  %s\n", i+1, h.Turns[i].Label())
		}
		fmt.Fprintf(&b, "Run /rewind %d to execute. Files stay unchanged.", total-index)
		m.addSystemEntry(b.String())
		return m, nil
	}
	return m.executeRewind(h, index)
}

func (m *tuiModel) executeRewind(h rewind.History, index int) (tea.Model, tea.Cmd) {
	m.modals.rewind = nil
	defer m.updateLayout()
	if m.taskBusy() {
		m.addSystemEntry("Cannot rewind while a task is running.")
		return m, nil
	}
	ctx := context.Background()
	removed, err := m.client.RewindSessionIfCurrent(ctx, m.sessionID, len(h.Turns)-index, h.Digest)
	if err != nil {
		m.addSystemEntry("Rewind failed: " + err.Error())
		return m, nil
	}
	if removed == 0 {
		m.addSystemEntry("No turns were rewound.")
		return m, nil
	}
	m.rewindPreview = rewind.Preview{}
	turn := h.Turns[index]
	m.run.resetStream()
	m.scrolledUp = false
	m.answer = answerScroll{}
	m.usage.resetCompaction()
	m.usage.clearLastRequest()
	m.input.composer.SetValue(terminaltext.Sanitize(turn.Text))
	m.input.composer.CursorEnd()
	saved, err := m.client.GetSession(ctx, m.sessionID)
	if err != nil {
		m.addSystemEntry(fmt.Sprintf("Rewound %d turn(s), but failed to reload session: %v", removed, err))
		return m, nil
	}
	m.sessionTitle = saved.Title
	m.restoreTranscript(saved)
	m.ensureAgentMetrics("lead").ContextInputTokens = 0
	notice := fmt.Sprintf("Rewound %d turn(s). Files unchanged.", removed)
	if turn.Attachments {
		notice += " Review attachments before sending. File mentions will use current contents. Reattach any media."
	}
	m.addSystemEntry(notice)
	return m, nil
}

func (m *tuiModel) rewindRows() int { return max(1, min(9, m.overlayMaxRows-8)) }

func (m *tuiModel) handleRewindKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.modals.rewind
	key := msg.String()
	rows := m.rewindRows()
	if p.confirm {
		switch key {
		case "enter":
			return m.executeRewind(p.history, p.matches[p.selected])
		case "esc", "n":
			p.confirm = false
			p.preview = nil
			p.scroll = 0
		case "up":
			p.scroll = max(0, p.scroll-1)
		case "down":
			p.scroll++
		case "pgup":
			p.scroll = max(0, p.scroll-rows)
		case "pgdown":
			p.scroll += rows
		case "home":
			p.scroll = 0
		case "end":
			p.scroll = len(p.preview)
		}
	} else {
		switch key {
		case "esc":
			m.modals.rewind = nil
		case "enter":
			if len(p.matches) > 0 {
				p.confirm = true
			}
		case "up":
			p.selected--
		case "down":
			p.selected++
		case "pgup":
			p.selected -= rows
		case "pgdown":
			p.selected += rows
		case "home":
			p.selected = 0
		case "end":
			p.selected = len(p.matches) - 1
		case "backspace":
			r := []rune(p.query)
			if len(r) > 0 {
				p.search(string(r[:len(r)-1]))
			}
		case "ctrl+u":
			p.search("")
		default:
			if text := msg.Key().Text; text != "" {
				p.search(p.query + text)
			}
		}
		p.selected = max(0, min(p.selected, len(p.matches)-1))
	}
	m.updateLayout()
	return m, nil
}

func (m *tuiModel) renderRewind(width int) string {
	p := m.modals.rewind
	w := max(1, width-4)
	rows := m.rewindRows()
	var lines []string
	clip := func(s string) string { return ansi.Truncate(s, w, "…") }
	if p.confirm {
		idx := p.matches[p.selected]
		if p.preview == nil || p.previewWidth != w {
			turn := p.history.Turns[idx]
			text := terminaltext.Sanitize(turn.Text)
			if turn.Attachments {
				text = "[Review attachments before sending]\n" + text
			}
			p.preview = strings.Split(ansi.Hardwrap(text, w, true), "\n")
			p.previewWidth = w
		}
		p.scroll = min(p.scroll, max(0, len(p.preview)-rows))
		lines = append(lines, clip(fmt.Sprintf("Rewind to before #%d?", idx+1)))
		lines = append(lines, p.preview[p.scroll:min(len(p.preview), p.scroll+rows)]...)
		lines = append(lines, clip(fmt.Sprintf("Remove %d turn(s) · Files unchanged", len(p.history.Turns)-idx)), styleTextMuted().Render(clip("Enter rewind · Esc back · ↑↓ scroll")))
	} else {
		lines = append(lines, clip(fmt.Sprintf("Rewind conversation · %d/%d", len(p.matches), len(p.history.Turns))), clip("Search  "+terminaltext.Sanitize(p.query)+"▏"))
		if len(p.matches) == 0 {
			lines = append(lines, "No matches")
		} else {
			start := max(0, min(p.selected-rows/2, len(p.matches)-rows))
			for i := start; i < min(len(p.matches), start+rows); i++ {
				idx := p.matches[i]
				label := fmt.Sprintf("#%d  %s", idx+1, p.history.Turns[idx].Label())
				if i == p.selected {
					lines = append(lines, styleSelectedRow().Render(clip("› "+label)))
				} else {
					lines = append(lines, clip("  "+label))
				}
			}
			lines = append(lines, clip(fmt.Sprintf("Remove %d turn(s) · Files unchanged", len(p.history.Turns)-p.matches[p.selected])))
		}
		lines = append(lines, styleTextMuted().Render(clip("↑↓ move · Enter preview · Esc cancel")))
	}
	return renderCardSurface(panelCardStyle(width), strings.Join(lines, "\n"))
}
