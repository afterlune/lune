package tui

import "github.com/charmbracelet/x/ansi"

// The live answer becomes a transcript entry on completion. Keep its identity
// across reflows and later automatic turns, never an absolute screen position.
type answerScroll struct {
	entryID string
	held    bool
	// Preserve the page within the answer when a tool group above it collapses.
	offset int
	// A deliberate return to the bottom opts out for this segment only.
	followTail bool
}

func (m *tuiModel) awayFromBottom() bool {
	return m.scrolledUp || m.answer.held
}

func (m *tuiModel) followBottom() {
	m.scrolledUp = false
	m.answer = answerScroll{followTail: !m.run.streamTextEmpty()}
	m.view.invalidateLive()
	m.viewport.GotoBottom()
}

func (m *tuiModel) afterScroll() {
	if m.viewport.AtBottom() {
		if m.awayFromBottom() {
			m.followBottom()
		}
		return
	}
	m.scrolledUp = true
	if m.answer.held {
		m.answer.offset = m.viewport.YOffset() - m.answerRow()
	}
	m.view.invalidateLive()
}

// A tool boundary ends the provisional answer. A previous turn still being
// read takes precedence over events from a new execution.
func (m *tuiModel) endAnswerSegment() {
	if m.answer.entryID == "" || !m.answer.held {
		m.answer = answerScroll{}
	}
}

func (m *tuiModel) liveAnswer() bool {
	return m.answer.entryID == "" && !m.answer.followTail && !m.run.restoringSession && !m.run.streamTextEmpty()
}

func (m *tuiModel) answerLine() int {
	if m.answer.entryID != "" {
		for i := len(m.view.entryLineRanges) - 1; i >= 0; i-- {
			r := m.view.entryLineRanges[i]
			if r.EntryIndex >= 0 && r.EntryIndex < len(m.entries) && m.entries[r.EntryIndex].ID == m.answer.entryID {
				return r.StartLine
			}
		}
	} else if m.liveAnswer() && m.view.liveAnswerLine >= 0 {
		return len(m.view.transcriptLines) - m.view.liveLines + m.view.liveAnswerLine
	}
	return -1
}

func (m *tuiModel) answerRow() int {
	line := m.answerLine()
	if line < 0 || line > len(m.view.transcriptLines) {
		return -1
	}
	// Convert the logical line to the visual rows Bubbles counts for SoftWrap.
	row := line
	if m.viewport.SoftWrap {
		width := max(1, m.viewport.Width()-m.viewport.Style.GetHorizontalFrameSize())
		for _, s := range m.view.transcriptLines[:line] {
			row += max(0, (ansi.StringWidth(s)-1)/width)
		}
	}
	return row
}

func (m *tuiModel) positionTranscript() {
	if m.scrolledUp && (!m.answer.held || m.answer.offset < 0) {
		return
	}
	row := m.answerRow()
	if row < 0 {
		if !m.awayFromBottom() {
			m.viewport.GotoBottom()
		}
		return
	}
	// SetYOffset clamps the target to the last full screen.
	m.viewport.SetYOffset(row + m.answer.offset)
	if !m.scrolledUp {
		m.answer.held = !m.viewport.AtBottom()
		if m.answer.held && m.liveAnswer() && m.view.streamReveal.active {
			m.finishStreamReveal()
			m.view.livePartial = true
		}
	}
}
