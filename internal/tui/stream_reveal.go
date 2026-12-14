package tui

import (
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

const streamRevealInterval = 24 * time.Millisecond

// streamRevealState paces bursty SSE text deltas so live prose grows smoothly
// across render frames while automatically catching up when bursts accumulate.
type streamRevealState struct {
	active     bool
	shown      int
	pending    bool
	generation uint64
}

type streamRevealFrameMsg struct {
	generation        uint64
	bindingGeneration uint64
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// advanceStreamCursor advances the visible UTF-8 byte offset within text using
// adaptive chunk sizing so short bursts glide smoothly and large bursts catch up quickly.
func advanceStreamCursor(text string, shown int) int {
	if shown >= len(text) {
		return len(text)
	}
	if shown < 0 {
		shown = 0
	}
	remaining := len(text) - shown
	var step int
	switch {
	case remaining <= 24:
		// Small single-token deltas render immediately without artificial timer lag.
		return len(text)
	case remaining <= 160:
		step = max(24, remaining/4)
	default:
		step = max(40, remaining/2)
	}
	target := min(len(text), shown+step)
	for target < len(text) && !utf8.RuneStart(text[target]) {
		target++
	}
	if target > 0 && target < len(text) && isASCIIWordByte(text[target-1]) && isASCIIWordByte(text[target]) {
		extra := 0
		for extra < 6 && target+extra < len(text) && isASCIIWordByte(text[target+extra]) {
			extra++
		}
		if target+extra == len(text) || !isASCIIWordByte(text[target+extra]) {
			target += extra
		}
	}
	return target
}

func tailLines(text string, maxLines int) string {
	if maxLines <= 0 || text == "" {
		return text
	}
	count := 0
	for i := len(text) - 1; i >= 0; i-- {
		if text[i] == '\n' {
			count++
			if count > maxLines {
				return text[i+1:]
			}
		}
	}
	return text
}

func (m *tuiModel) canRevealStream() bool {
	return m.run.running && !m.run.restoringSession && !m.run.planFound && !m.scrolledUp &&
		!m.input.selecting && !m.input.composerSelecting && !m.hasSelection() &&
		m.activeCardKind() == cardNone && m.modals.active() == modalNone
}

func (m *tuiModel) onStreamTextDelta(prevLen int) {
	sr := &m.view.streamReveal
	if !m.canRevealStream() {
		sr.active = false
		sr.shown = len(m.run.currentStreamText)
		return
	}
	if !sr.active {
		sr.active = true
		sr.shown = min(prevLen, len(m.run.currentStreamText))
	}
	if sr.shown >= prevLen {
		sr.shown = advanceStreamCursor(m.run.currentStreamText, sr.shown)
	}
	if sr.shown >= len(m.run.currentStreamText) {
		sr.active = false
	}
}

func (m *tuiModel) nextStreamRevealFrame() tea.Cmd {
	sr := &m.view.streamReveal
	if !sr.active {
		return nil
	}
	if !m.canRevealStream() || sr.shown >= len(m.run.currentStreamText) {
		m.finishStreamReveal()
		return nil
	}
	if sr.pending {
		return nil
	}
	sr.pending = true
	generation, binding := sr.generation, m.bindingGeneration
	return tea.Tick(streamRevealInterval, func(time.Time) tea.Msg {
		return streamRevealFrameMsg{generation: generation, bindingGeneration: binding}
	})
}

func (m *tuiModel) advanceStreamReveal(msg streamRevealFrameMsg) {
	sr := &m.view.streamReveal
	if msg.generation != sr.generation || !m.matchesBinding(msg.bindingGeneration) {
		return
	}
	sr.pending = false
	if !sr.active || !m.canRevealStream() {
		m.finishStreamReveal()
		return
	}
	next := advanceStreamCursor(m.run.currentStreamText, sr.shown)
	if next != sr.shown {
		sr.shown = next
		m.view.invalidateLive()
	}
	if sr.shown >= len(m.run.currentStreamText) {
		sr.active = false
	}
	if m.view.liveDirty {
		m.refreshViewportContent()
	}
}

func (m *tuiModel) finishStreamReveal() {
	sr := &m.view.streamReveal
	wasPartial := sr.active && sr.shown < len(m.run.currentStreamText)
	sr.active = false
	sr.shown = len(m.run.currentStreamText)
	sr.pending = false
	sr.generation++
	if wasPartial {
		m.view.invalidateLive()
	}
}

func (m *tuiModel) resetStreamReveal() {
	sr := &m.view.streamReveal
	sr.active = false
	sr.shown = 0
	sr.pending = false
	sr.generation++
}

func (m *tuiModel) visibleAssistantStreamText(tailPreview bool) string {
	sr := &m.view.streamReveal
	if sr.active && !m.run.planFound {
		shown := min(sr.shown, len(m.run.currentStreamText))
		if shown < len(m.run.currentStreamText) {
			visible := m.run.currentStreamText[:shown]
			if tailPreview {
				return tailLines(visible, liveMarkdownTailLines)
			}
			return visible
		}
	}
	if tailPreview {
		return m.run.assistantTail.RenderInput()
	}
	return m.run.currentStreamText
}
