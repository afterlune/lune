package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/charmbracelet/x/ansi"
)

func readingModel() *tuiModel {
	m := newTUIModel(nil, nil, "reading")
	m.width, m.height, m.layoutReady = 68, 20, true
	m.run.processing, m.run.runningExecution = true, "turn"
	m.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "Explain", ExecutionID: "turn"},
		{Kind: KindTool, ToolName: "command", ToolCommand: "ls", ExecutionID: "turn"},
	}
	m.updateLayout()
	return m
}

func longReply() string {
	var b strings.Builder
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&b, "第%02d行 你好世界\n", i)
	}
	return b.String()
}

func requireTop(t *testing.T, m *tuiModel, want string) {
	t.Helper()
	screen := ansi.Strip(m.viewport.View())
	if !strings.Contains(strings.Split(screen, "\n")[0], want) {
		t.Fatalf("first row missing %q, scroll=%+v manual=%v offset=%d\n%s", want, m.answer, m.scrolledUp, m.viewport.YOffset(), screen)
	}
}

func TestAnswerScrollHoldsThroughCompletionAndNextTurn(t *testing.T) {
	m := readingModel()
	m.run.appendStreamDelta("第00行 你好世界\n")
	m.view.invalidateLive()
	m.updateLayout()
	if !m.viewport.AtBottom() || m.awayFromBottom() {
		t.Fatal("short answers should still follow")
	}
	m.run.appendStreamDelta(strings.TrimPrefix(longReply(), "第00行 你好世界\n"))
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "第00行")
	if m.scrolledUp || !m.answer.held || !strings.Contains(scrollPillText(m), "alt+end") {
		t.Fatal("automatic hold must leave Esc available")
	}
	m.run.appendStreamDelta("LAST")
	m.view.invalidateLive()
	m.updateLayout()
	if !m.view.livePartial || strings.Contains(m.view.liveContent, "LAST") {
		t.Fatal("subsequent deltas should reuse the held screen")
	}
	m.width, m.height = 40, 28
	m.updateLayout()
	requireTop(t, m, "第00行")
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted}})
	requireTop(t, m, "第00行")
	if !strings.Contains(m.viewport.GetContent(), "LAST") {
		t.Fatal("missing final content")
	}
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "queued"}}
	m.handleRuntimeEvent(core.Event{Kind: core.EventTaskStarted, ExecutionID: "queued", TaskID: "next"})
	m.handleRuntimeEvent(core.Event{Kind: core.EventToolStarted, ExecutionID: "queued", Tool: core.ToolCall{ID: "cmd", Name: "command"}})
	m.run.appendStreamDelta("Second response")
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "第00行")
	m.resetSessionState()
	if m.awayFromBottom() || m.answer.entryID != "" {
		t.Fatal("session inherited the anchor")
	}
}

func TestAnswerScrollManualAndToolBoundary(t *testing.T) {
	m := readingModel()
	m.run.appendStreamDelta(longReply())
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "第00行")
	m.run.appendStreamDelta("end one\n")
	m.view.invalidateLive()
	m.updateLayout()
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	if !m.scrolledUp {
		t.Fatal("page down must take control")
	}
	line := m.viewport.YOffset()
	m.run.appendStreamDelta("end two\n")
	m.view.invalidateLive()
	m.updateLayout()
	if line != m.viewport.YOffset() {
		t.Fatal("manual reading position changed")
	}
	for i := 0; i < 60 && !m.viewport.AtBottom(); i++ {
		m.Update(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	}
	m.run.appendStreamDelta("end three\n")
	m.view.invalidateLive()
	m.updateLayout()
	if m.awayFromBottom() || !strings.Contains(ansi.Strip(m.viewport.View()), "end three") {
		t.Fatal("wheel to bottom did not resume following")
	}
	m.handleRuntimeEvent(core.Event{Kind: core.EventToolStarted, ExecutionID: "turn", Tool: core.ToolCall{ID: "cmd", Name: "command"}})
	m.run.appendStreamDelta("Final\n" + longReply())
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "Final")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModAlt})
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted}})
	if m.awayFromBottom() || !m.viewport.AtBottom() || !strings.Contains(ansi.Strip(m.viewport.View()), "第69行") {
		t.Fatal("Alt+End must opt out through completion")
	}
}

func TestAnswerScrollToolReleasesOnlyAutomaticHold(t *testing.T) {
	for _, manual := range []bool{false, true} {
		m := readingModel()
		m.run.appendStreamDelta(longReply())
		m.view.invalidateLive()
		m.updateLayout()
		m.handleRuntimeEvent(core.Event{Kind: core.EventToolStarted, AgentID: "child", Tool: core.ToolCall{ID: "child", Name: "command"}})
		requireTop(t, m, "第00行")
		if manual {
			m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
		}
		m.handleRuntimeEvent(core.Event{Kind: core.EventToolStarted, ExecutionID: "turn", Tool: core.ToolCall{ID: "lead", Name: "command"}})
		if m.awayFromBottom() != manual || !m.entries[len(m.entries)-2].AssistantNarration {
			t.Fatalf("narration transition manual=%v scroll=%+v", manual, m.answer)
		}
	}
}

func TestAnswerScrollFinalOnlyPlanAndEsc(t *testing.T) {
	m := readingModel()
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted, Response: mustPlanResponseJSON(longReply())}})
	requireTop(t, m, "Proposed Plan")
	m = readingModel()
	m.run.appendStreamDelta("代码\n\n```go\n" + strings.Repeat("println(1)\n", 50) + "```")
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "代码")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.run.processing {
		t.Fatal("automatic hold consumed Esc")
	}
}

func TestAnswerScrollSingleResponseAndHistory(t *testing.T) {
	m := readingModel()
	reply := "开头 " + strings.Repeat("中文自动换行测试", 230)
	raw := []byte(fmt.Sprintf(`{"output":[{"type":"message","role":"assistant","content":%q}]}`, reply))
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted, Response: raw}})
	requireTop(t, m, "开头")
	history := newTUIModel(nil, nil, "history")
	history.width, history.height = m.width, m.height
	history.entries = m.entries
	history.updateLayout()
	if history.awayFromBottom() || !history.viewport.AtBottom() {
		t.Fatal("opening history should keep the normal bottom position")
	}
}

func TestAnswerScrollExactFitAndSoftWrap(t *testing.T) {
	m := readingModel()
	m.viewport.SetWidth(10)
	m.viewport.SetHeight(3)
	m.viewport.SoftWrap = true
	m.answer.entryID = "answer"
	m.entries = []TranscriptEntry{{ID: "answer", Kind: KindAssistant}}
	m.view.entryLineRanges = []entryLineRange{{EntryIndex: 0, StartLine: 1}}
	m.view.transcriptLines = []string{"0123456789abcdef", "first", "second", "third"}
	m.publishTranscript()
	if m.awayFromBottom() || !m.viewport.AtBottom() {
		t.Fatal("an exact fit should not show the scroll hint")
	}
	m.view.transcriptLines = append(m.view.transcriptLines, "fourth")
	m.publishTranscript()
	requireTop(t, m, "first")
	if !m.answer.held || m.viewport.YOffset() != 2 {
		t.Fatal("answer lost the wrapped prefix")
	}
}

func TestAnswerScrollLateReceiptKeepsPreviousReply(t *testing.T) {
	m := readingModel()
	m.run.appendStreamDelta(longReply())
	m.view.invalidateLive()
	m.updateLayout()
	m.run.queuedTurns = []QueuedItem{{ExecutionID: "queued"}}
	m.run.awaitingTurns = map[string]uint64{"turn": 1}
	m.entries = append(m.entries, TranscriptEntry{Kind: KindQueued, ToolCallID: "queued", Text: "Next question"})
	m.handleRuntimeEvent(core.Event{Kind: core.EventTaskFinished, ExecutionID: "turn", Status: core.TaskCompleted})
	m.handleRuntimeEvent(core.Event{Kind: core.EventTaskStarted, ExecutionID: "queued", TaskID: "next"})
	requireTop(t, m, "第00行")
	if m.entries[len(m.entries)-1].Kind != KindUser {
		t.Fatal("the queued question must follow the previous reply")
	}
	m.run.appendStreamDelta("Second response")
	m.view.invalidateLive()
	m.updateLayout()
	requireTop(t, m, "第00行")
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted, Response: mustPlanResponseJSON(longReply())}})
	requireTop(t, m, "Proposed Plan")
	if m.run.currentStreamText != "Second response" {
		t.Fatal("receipt replaced the new stream")
	}
}

func TestAnswerScrollManualPageSurvivesToolCollapse(t *testing.T) {
	m := readingModel()
	for i := 0; i < 6; i++ {
		m.entries = append(m.entries, TranscriptEntry{Kind: KindTool, ExecutionID: "turn", ToolName: "command", ToolCommand: "echo test"})
	}
	m.run.appendStreamDelta(longReply())
	m.view.invalidateLive()
	m.updateLayout()
	m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	top := strings.TrimSpace(strings.Split(ansi.Strip(m.viewport.View()), "\n")[0])
	if top == "" {
		t.Fatal("expected text on the selected page")
	}
	m.finishTurn(turnFinishedMsg{executionID: "turn", result: core.TurnResult{Status: core.TaskCompleted}})
	requireTop(t, m, top)
}
