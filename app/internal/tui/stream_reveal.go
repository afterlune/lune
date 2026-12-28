package tui

import (
	"time"

	"github.com/afterlune/lune/app/internal/tui/markdown"
	"github.com/rivo/uniseg"

	tea "charm.land/bubbletea/v2"
)

const streamRevealInterval = time.Second / 60

// streamRevealState paces bursty SSE text deltas so live prose grows smoothly
// across render frames while automatically catching up when bursts accumulate.
type streamRevealState struct {
	active     bool
	reasoning  bool
	tail       *markdown.LiveTail
	backlog    []arrival
	last       time.Time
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

type arrival struct {
	end int
	at  time.Time
}

// Bound both measurement and display work to the pending viewport region.
func advanceStreamCursor(text string, shown, width int, age time.Duration) int {
	width = max(1, width)
	if age >= 300*time.Millisecond {
		return len(text)
	}
	cells := 0
	state := -1
	for rest := text[shown:]; len(rest) > 0; {
		cluster, next, w, n := uniseg.FirstGraphemeClusterInString(rest, state)
		if cluster == "\n" || cluster == "\r\n" {
			w = width - cells%width
		}
		if cluster == "\t" {
			w = 4
		}
		cells += w
		if cells >= 16*width {
			return len(text)
		}
		rest, state = next, n
	}
	if cells <= min(width, 16) {
		return len(text)
	}
	budget := min(width, max(3, (cells+7)/8))
	fast := cells >= 4*width || age >= 120*time.Millisecond
	if fast {
		budget = max(budget, (cells+2)/3)
	}
	state = -1
	used := 0
	for shown < len(text) && used < budget {
		cluster, _, w, n := uniseg.FirstGraphemeClusterInString(text[shown:], state)
		state = n
		shown += len(cluster)
		if cluster == "\n" || cluster == "\r\n" {
			if !fast {
				return shown
			}
			used += width - used%width
		} else if cluster == "\t" {
			used += 4
		} else {
			used += w
		}
	}
	if shown > 0 && shown < len(text) && isASCIIWordByte(text[shown-1]) {
		end := shown
		for end < len(text) && end-shown < 6 && isASCIIWordByte(text[end]) {
			end++
		}
		if end == len(text) || (text[end] < 128 && !isASCIIWordByte(text[end])) {
			return end
		}
	}
	return shown
}

func (m *tuiModel) canRevealStream() bool {
	return m.run.processing && !m.run.restoringSession && !m.run.planFound && !m.awayFromBottom() &&
		!m.input.workingSelecting && !m.input.selecting && !m.input.composerSelecting && !m.hasSelection() &&
		m.activeCardKind() == cardNone && m.modals.active() == modalNone
}

func (m *tuiModel) streamText(reasoning bool) string {
	if reasoning {
		return m.run.currentReasoningText
	}
	return m.run.currentStreamText
}

func (m *tuiModel) onStreamDelta(prev int, reasoning bool, now time.Time) {
	sr := &m.view.streamReveal
	text := m.streamText(reasoning)
	if !m.canRevealStream() || reasoning && m.run.reasoningLiveCollapsed {
		m.resetStreamReveal()
		m.markStreamDirty()
		return
	}
	if prev == 0 || sr.reasoning != reasoning || sr.tail == nil {
		m.resetStreamReveal()
		sr.reasoning = reasoning
		sr.tail = markdown.NewLiveTail(liveMarkdownTailLines)
		sr.tail.Append(text[:prev])
		sr.shown = prev
	}
	sr.active = true
	sr.backlog = append(sr.backlog, arrival{len(text), now})
	if !sr.pending && now.Sub(sr.last) >= streamRevealInterval {
		sr.advance(text, m.width-4, now)
		m.markStreamDirty()
	}
}

func (sr *streamRevealState) advance(text string, width int, now time.Time) {
	next := advanceStreamCursor(text, sr.shown, width, now.Sub(sr.backlog[0].at))
	sr.tail.Append(text[sr.shown:next])
	sr.shown = next
	sr.last = now
	for len(sr.backlog) > 0 && sr.backlog[0].end <= next {
		sr.backlog = sr.backlog[1:]
	}
	sr.active = next < len(text)
}

func (m *tuiModel) nextStreamRevealFrame() tea.Cmd {
	sr := &m.view.streamReveal
	if !sr.active {
		return nil
	}
	if !m.canRevealStream() || sr.shown >= len(m.streamText(sr.reasoning)) || sr.reasoning && m.run.reasoningLiveCollapsed {
		m.finishStreamReveal()
		return nil
	}
	if sr.pending {
		return nil
	}
	sr.pending = true
	generation, binding := sr.generation, m.bindingGeneration
	return tea.Tick(max(0, streamRevealInterval-time.Since(sr.last)), func(time.Time) tea.Msg {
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
	text := m.streamText(sr.reasoning)
	if sr.shown >= len(text) {
		m.finishStreamReveal()
		return
	}
	sr.advance(text, m.width-4, time.Now())
	m.view.invalidateLive()
	m.refreshViewportContent()
}

func (m *tuiModel) finishStreamReveal() {
	if m.view.streamReveal.active {
		m.view.invalidateLive()
	}
	m.resetStreamReveal()
}

func (m *tuiModel) resetStreamReveal() {
	sr := &m.view.streamReveal
	*sr = streamRevealState{generation: sr.generation + 1}
}

func (m *tuiModel) visibleStreamText(reasoning, tailPreview bool) string {
	sr := &m.view.streamReveal
	text := m.streamText(reasoning)
	if sr.active && sr.reasoning == reasoning && !m.run.planFound && sr.shown < len(text) {
		if tailPreview {
			return sr.tail.RenderInput()
		}
		return text[:sr.shown]
	}
	if tailPreview {
		if reasoning {
			return m.run.reasoningTail.RenderInput()
		}
		return m.run.assistantTail.RenderInput()
	}
	return text
}
