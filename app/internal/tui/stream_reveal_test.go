package tui

import (
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
)

func TestStreamRevealPacesBurstsAndPreservesUTF8(t *testing.T) {
	m := newTUIModel(nil, nil, "stream-reveal")
	m.width = 90
	m.height = 30
	m.run.processing = true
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
	firstStep := advanceStreamCursor(large, 0, 90, 0)
	if firstStep <= 0 || firstStep > 210 {
		t.Fatalf("expected controlled catch-up of large burst, got %d", firstStep)
	}

	m := newTUIModel(nil, nil, "stream-flush")
	m.width = 90
	m.height = 30
	m.run.processing = true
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

	// Ordinary typing must not dump the pending text.
	m.Update(tea.KeyPressMsg(tea.Key{Code: 'x'}))
	if !m.view.streamReveal.active || m.view.streamReveal.shown != before {
		t.Fatalf("typing disturbed reveal: active=%v", m.view.streamReveal.active)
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

func TestRevealReplay(t *testing.T) {
	for _, rate := range []int{20, 70, 110, 250, 300, 600, 1000} {
		m := newTUIModel(nil, nil, "replay")
		m.width, m.height, m.run.processing = 96, 32, true
		sr := &m.view.streamReveal
		start := time.Unix(100, 0)
		var waits []time.Duration
		for i := 0; i < rate*2; i++ {
			now := start.Add(time.Second * time.Duration(i) / time.Duration(rate))
			prev := len(m.run.currentStreamText)
			m.run.appendStreamDelta("中")
			m.onStreamDelta(prev, false, now)
			if sr.active {
				waits = append(waits, now.Sub(sr.backlog[0].at))
			} else {
				waits = append(waits, 0)
			}
		}
		sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
		p95 := waits[len(waits)*95/100]
		t.Log(rate, p95)
		if p95 > 120*time.Millisecond {
			t.Errorf("lag at %d: %v", rate, p95)
		}
		m.finishStreamReveal()
		if m.visibleStreamText(false, false) != strings.Repeat("中", rate*2) {
			t.Fatal("lost text")
		}
	}
}

func TestRevealClustersAndDeadlines(t *testing.T) {
	for _, unit := range []string{"👩🏽‍💻", "é", "🇨🇳", "中"} {
		s := strings.Repeat(unit, 65)
		n := advanceStreamCursor(s, 0, 80, 0)
		if n == 0 || n%len(unit) != 0 {
			t.Fatalf("split %q at %d", unit, n)
		}
	}
	for _, size := range []int{4096, 65536} {
		if advanceStreamCursor(strings.Repeat("x", size), 0, 80, 0) != size {
			t.Fatal("large burst not drained")
		}
	}
	if advanceStreamCursor(strings.Repeat("中", 100), 0, 80, 300*time.Millisecond) != 300 {
		t.Fatal("deadline missed")
	}
}

func TestRevealExpandedReasoning(t *testing.T) {
	m := newTUIModel(nil, nil, "reasoning")
	m.width, m.height, m.run.processing = 90, 30, true
	m.run.reasoningLiveCollapsed = false
	m.updateLayout()
	send := func(kind, text string) {
		m.Update(runtimeEventMsg{event: core.Event{Kind: core.EventModelStream, Stream: &core.ModelStreamEvent{Type: kind, Delta: text}}})
	}
	reasoning := strings.Repeat("思考内容", 50)
	send("reasoning_delta", reasoning)
	if got := m.visibleStreamText(true, true); got == "" || got == reasoning {
		t.Fatal("expected partial reasoning")
	}
	send("text_delta", "answer")
	if len(m.entries) == 0 || m.entries[0].Text != reasoning || m.visibleStreamText(false, true) != "answer" {
		t.Fatal("reasoning transition lost content")
	}
}

func TestRevealKeepsCodeFenceAcrossTail(t *testing.T) {
	m := newTUIModel(nil, nil, "code")
	m.width, m.height, m.run.processing = 96, 32, true
	start := time.Unix(100, 0)
	prefix := "```go\n" + strings.Repeat("var x int\n", 50)
	m.run.appendStreamDelta(prefix)
	m.onStreamDelta(0, false, start)
	m.run.appendStreamDelta(strings.Repeat("var y int\n", 3))
	m.onStreamDelta(len(prefix), false, start.Add(time.Millisecond))
	if got := m.visibleStreamText(false, true); !strings.HasPrefix(got, "```\n") || strings.Contains(got, "var y") {
		t.Fatalf("unexpected preview: %q", got)
	}
}

func TestReplyDraftFencesLateAndDuplicateFrames(t *testing.T) {
	m := readingModel()
	m.run.taskSnapshot.TaskID = "attempt"
	m.applyDraft(&core.AnswerDraft{ID: "reply", ExecutionID: "turn", TaskID: "attempt", Text: "AB", Sequence: 2})
	send := func(id string, seq uint64, s string) {
		m.handleRuntimeEvent(core.Event{Kind: core.EventModelStream, ExecutionID: "turn", TaskID: "attempt", Stream: &core.ModelStreamEvent{StreamID: id, Sequence: seq, Type: "text_delta", Delta: s}})
	}
	send("reply", 2, "B")
	send("reply", 4, "D")
	if m.run.currentStreamText != "AB" {
		t.Fatal(m.run.currentStreamText)
	}
	send("reply", 3, "C")
	if m.run.currentStreamText != "ABC" {
		t.Fatal(m.run.currentStreamText)
	}
	send("retry", 1, "New")
	if m.run.currentStreamText != "New" {
		t.Fatal("retry joined two attempts")
	}
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted}})
	if last := m.entries[len(m.entries)-1]; last.ID != "retry" || last.Text != "New" {
		t.Fatalf("lost final identity: %+v", last)
	}
	send("retry", 2, "late")
	if m.run.currentStreamText != "" {
		t.Fatal("late frame resurrected the turn")
	}
}
