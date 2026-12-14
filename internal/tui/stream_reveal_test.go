package tui

import (
	"strings"
	"testing"
	"unicode/utf8"

	core "github.com/afterlune/lune/core"
	tea "charm.land/bubbletea/v2"
)

func TestStreamRevealPacesBurstsAndPreservesUTF8(t *testing.T) {
	m := newTUIModel(nil, nil, "stream-reveal")
	m.width = 90
	m.height = 30
	m.run.running = true
	m.run.runningExecution = "exec-stream-1"
	m.updateLayout()

	burst := "正在检查当前工作区的所有配置，确认环境依赖、权限模式以及运行时行为是否符合预期。"
	_, cmd := m.Update(runtimeEventMsg{
		event: core.Event{
			Kind:   core.EventModelStream,
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: burst},
		},
	})

	if !m.view.streamReveal.active || cmd == nil || !m.view.streamReveal.pending {
		t.Fatalf("expected burst delta to start paced reveal and schedule tick: active=%v pending=%v cmd=%v",
			m.view.streamReveal.active, m.view.streamReveal.pending, cmd != nil)
	}
	if !utf8.ValidString(m.view.liveContent) {
		t.Fatalf("partial liveContent must remain valid UTF-8: %q", m.view.liveContent)
	}
	if strings.Contains(m.view.liveContent, "是否符合预期") {
		t.Fatalf("entire burst appeared on the first frame instead of pacing:\n%s", m.view.liveContent)
	}

	// Advance frame ticks until all bytes are revealed.
	steps := 0
	for m.view.streamReveal.active && steps < 20 {
		steps++
		m.Update(streamRevealFrameMsg{
			generation:        m.view.streamReveal.generation,
			bindingGeneration: m.bindingGeneration,
		})
		if !utf8.ValidString(m.view.liveContent) {
			t.Fatalf("step %d produced invalid UTF-8 liveContent: %q", steps, m.view.liveContent)
		}
	}
	if m.view.streamReveal.active {
		t.Fatalf("streamReveal did not drain within %d frames (shown=%d/%d)", steps, m.view.streamReveal.shown, len(m.run.currentStreamText))
	}
	if !strings.Contains(m.view.liveContent, "是否符合预期") {
		t.Fatalf("final liveContent lost tail of burst:\n%s", m.view.liveContent)
	}
}

func TestStreamRevealCatchUpAndImmediateFlush(t *testing.T) {
	large := strings.Repeat("word ", 120) // 600 bytes > 160 catch-up threshold
	firstStep := advanceStreamCursor(large, 0)
	if firstStep < 250 {
		t.Fatalf("expected catch-up step >= half of large burst, got %d", firstStep)
	}

	m := newTUIModel(nil, nil, "stream-flush")
	m.width = 90
	m.height = 30
	m.run.running = true
	m.updateLayout()

	// Stale generation frames must be ignored.
	m.Update(runtimeEventMsg{
		event: core.Event{
			Kind:   core.EventModelStream,
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: strings.Repeat("Checking files step by step. ", 6)},
		},
	})
	before := m.view.streamReveal.shown
	m.advanceStreamReveal(streamRevealFrameMsg{
		generation:        m.view.streamReveal.generation + 99,
		bindingGeneration: m.bindingGeneration,
	})
	if m.view.streamReveal.shown != before {
		t.Fatalf("stale streamRevealFrameMsg changed cursor: %d -> %d", before, m.view.streamReveal.shown)
	}

	// User keypress finishes stream pacing immediately without dropping text.
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'x'}))
	if m.view.streamReveal.active || !strings.Contains(m.view.liveContent, "Checking files step by step.") {
		t.Fatalf("expected user input to flush remaining stream text immediately: active=%v", m.view.streamReveal.active)
	}

	// Tool start flushes full narration (not truncated by pacing) into transcript entry.
	m.Update(runtimeEventMsg{
		event: core.Event{
			Kind:   core.EventModelStream,
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: strings.Repeat("Running command now. ", 6)},
		},
	})
	m.Update(runtimeEventMsg{
		event: core.Event{
			Kind: core.EventToolStarted,
			Tool: core.ToolCall{ID: "t1", Name: "command", Arguments: []byte(`{"command":"ls"}`)},
		},
	})
	if m.view.streamReveal.active || len(m.entries) < 2 || !m.entries[0].AssistantNarration || !strings.HasSuffix(m.entries[0].Text, "Running command now.") {
		t.Fatalf("expected EventToolStarted to flush complete canonical narration: entries=%+v", m.entries)
	}
}
