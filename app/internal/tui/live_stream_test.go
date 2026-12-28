package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/extensions/mcp"
	core "github.com/afterlune/lune/app/internal/host"
)

func TestRunStateStreamsIntoBoundedTailAndKeepsCanonicalText(t *testing.T) {
	run := newRunState()
	for line := 0; line < 1000; line++ {
		run.appendStreamDelta("line\n")
	}
	if strings.Count(run.currentStreamText, "line\n") != 1000 {
		t.Fatalf("canonical stream lost text: %d lines", strings.Count(run.currentStreamText, "line\n"))
	}
	if got := strings.Count(run.assistantTail.RenderInput(), "\n"); got > liveMarkdownTailLines {
		t.Fatalf("live tail retained %d separators, want at most %d", got, liveMarkdownTailLines)
	}
}

func TestRunStateTracksVisibleStreamTextIncrementally(t *testing.T) {
	run := newRunState()
	run.appendStreamDelta(" \n")
	if !run.streamTextEmpty() {
		t.Fatal("whitespace-only stream should stay visually empty")
	}
	run.appendStreamDelta(" visible")
	if run.streamTextEmpty() {
		t.Fatal("visible stream delta was not recorded")
	}
	run.resetStream()
	if !run.streamTextEmpty() {
		t.Fatal("reset stream retained visible-text state")
	}
	run.currentStreamText = "restored text"
	if run.streamTextEmpty() {
		t.Fatal("directly restored stream text should use the exact fallback")
	}
}

func TestRunStateIncrementallySplitsProposedPlanAcrossDeltas(t *testing.T) {
	run := newRunState()
	for _, delta := range []string{
		"Start.\n`<proposed_plan>`\n",
		"<proposed_",
		"plan>## Steps\n1. Read files\n",
		"</proposed_",
		"plan>\nDone.",
	} {
		run.appendStreamDelta(delta)
	}
	if !run.planFound || !run.planComplete {
		t.Fatalf("plan stream state = found:%v complete:%v", run.planFound, run.planComplete)
	}
	if got := strings.TrimSpace(run.planBeforeTail.RenderInput()); !strings.Contains(got, "Start.") || !strings.Contains(got, "`<proposed_plan>`") {
		t.Fatalf("plan preamble = %q", got)
	}
	if got := strings.TrimSpace(run.planTail.RenderInput()); !strings.Contains(got, "## Steps") || !strings.Contains(got, "Read files") {
		t.Fatalf("plan body = %q", got)
	}
	if got := strings.TrimSpace(run.planAfterTail.RenderInput()); got != "Done." {
		t.Fatalf("plan suffix = %q", got)
	}
	if strings.Contains(run.currentStreamText, "<proposed_plan>") == false || !strings.Contains(run.currentStreamText, "Done.") {
		t.Fatalf("canonical stream changed: %q", run.currentStreamText)
	}
}

func TestStreamDirtyInvalidatesLiveOutputImmediately(t *testing.T) {
	m := newTUIModel(nil, nil, "stream-live")
	m.width, m.height = 100, 30
	m.run.processing = true
	event := core.Event{
		Kind:    core.EventModelStream,
		AgentID: "lead",
		Stream:  &core.ModelStreamEvent{Type: "text_delta", Delta: "pending output"},
	}
	updated, _ := m.handleRuntimeEvent(event)
	current := updated.(*tuiModel)
	if !strings.Contains(current.view.liveContent, "pending output") {
		t.Fatalf("the next event update should show the delta without a timer: %q", current.view.liveContent)
	}
}

func TestMCPOverrideChangeIsShownInTranscript(t *testing.T) {
	m := newTUIModel(nil, nil, "mcp-override")
	payload, err := json.Marshal(mcp.OverrideChange{
		Server: "search", Implementation: "builtin", Reason: "connection_lost",
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := m.handleRuntimeEvent(core.Event{
		Kind: core.EventExtension,
		Extension: &core.ExtensionEvent{
			Extension: mcp.ExtensionName,
			Type:      mcp.EventOverrideChanged,
			Payload:   payload,
		},
	})
	current := updated.(*tuiModel)
	if len(current.entries) != 1 || current.entries[0].Kind != KindSystem || !strings.Contains(current.entries[0].Text, "Built-in tools are active") {
		t.Fatalf("MCP fallback notification entries = %#v", current.entries)
	}
}

func TestSubagentStreamFollowsCardExpansion(t *testing.T) {
	m := newTUIModel(nil, nil, "subagent-live")
	m.width, m.height = 100, 30
	m.run.processing = true
	m.entries = []TranscriptEntry{
		{ID: "subagent-a", Kind: KindSubagent, AgentID: "a", AgentName: "researcher", SubagentRunning: true},
		{ID: "subagent-b", Kind: KindSubagent, AgentID: "b", AgentName: "reviewer", SubagentRunning: true},
	}
	m.refreshViewportContent()
	cached := m.view.cachedBlocks[0]
	live := m.view.liveContent
	lineCount, offset := len(m.view.transcriptLines), m.viewport.YOffset()

	for _, delta := range []string{"**live ", "output**"} {
		m.upsertSubagentStream(core.Event{
			AgentID: "a", AgentName: "researcher",
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: delta},
		})
	}
	m.upsertSubagentStream(core.Event{
		AgentID: "b", AgentName: "reviewer",
		Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: strings.Repeat("parallel output\n", 80)},
	})
	if got := m.entries[0].Text; got != "**live output**" {
		t.Fatalf("canonical subagent stream = %q", got)
	}
	if m.view.liveDirty || m.view.transcriptDirty || m.view.cachedBlocks[0] != cached {
		t.Fatal("collapsed subagent deltas must not invalidate the viewport")
	}
	m.refreshViewportContent()
	if m.view.liveContent != live || len(m.view.transcriptLines) != lineCount || m.viewport.YOffset() != offset {
		t.Fatal("collapsed streams changed the viewport")
	}
	toggle := func() {
		m.entries[0].SubagentExpanded = !m.entries[0].SubagentExpanded
		m.view.invalidateBlocks()
		m.refreshViewportContent()
	}
	toggle()
	if !strings.Contains(m.view.liveContent, "**live output**") || strings.Contains(m.view.liveContent, "parallel output") {
		t.Fatalf("only the expanded agent should show accumulated output: %q", m.view.liveContent)
	}
	if rendered := renderSubagentEntry(m.entries[0], 96); strings.Contains(rendered, "**live output**") || !strings.Contains(rendered, "live output below") {
		t.Fatalf("expanded running card should point to the live tail instead of rendering full text: %q", rendered)
	}
	if rendered := renderRoundChildEntry(m.entries[0], 96); strings.Contains(rendered, "live output**") || !strings.Contains(rendered, "live output below") {
		t.Fatalf("expanded tool round should leave live text to the live area: %q", rendered)
	}

	appendDelta := func(delta string) {
		m.upsertSubagentStream(core.Event{
			AgentID: "a", AgentName: "researcher",
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: delta},
		})
		m.refreshViewportContent()
	}
	appendDelta(" plus an update")
	if !strings.Contains(m.view.liveContent, "plus an update") {
		t.Fatal("expanded stream did not update")
	}
	toggle()
	appendDelta(" and a hidden update")
	if strings.Contains(m.view.liveContent, "Subagent researcher") ||
		!strings.HasSuffix(m.entries[0].Text, "and a hidden update") {
		t.Fatal("collapsed stream should keep accumulating without rendering")
	}
	toggle()
	appendDelta("\nfinal line")

	m.settleSubagentStream("a")
	m.upsertSubagentEntry("a", "researcher", "", false, 0)
	if len(m.run.subagentStreams) != 1 || m.run.subagentStreams["b"] == nil {
		t.Fatal("settling one agent should keep the other agent's stream active")
	}
	if got := m.entries[0].SubagentPreview; got != "final line" {
		t.Fatalf("settled preview = %q", got)
	}
	if !m.view.transcriptDirty {
		t.Fatal("settling should invalidate the transcript once")
	}
	if rendered := renderSubagentEntry(m.entries[0], 96); !strings.Contains(rendered, "live output") || strings.Contains(rendered, "**live output**") {
		t.Fatalf("completed expanded card should render full Markdown: %q", rendered)
	}
	m.refreshViewportContent()
	if strings.Contains(m.view.liveContent, "Subagent researcher") {
		t.Fatal("completed stream remained in the live area")
	}
	toggle()
	if rendered := renderSubagentEntry(m.entries[0], 96); !strings.Contains(rendered, "final line") || strings.Contains(rendered, "hidden update") {
		t.Fatalf("completed collapsed card should show only the summary: %q", rendered)
	}
}

func BenchmarkLiveStreamFrame_LongResponse(b *testing.B) {
	m := newTUIModel(nil, nil, "long-stream-bench")
	m.width, m.height = 120, 40
	m.run.processing = true
	m.run.appendStreamDelta(strings.Repeat("streaming response line\n", 20_000))
	m.view.invalidateLive()
	m.refreshLiveContent(m.width - 4)
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		m.run.appendStreamDelta(fmt.Sprintf("delta %d\n", index))
		m.view.invalidateLive()
		m.refreshLiveContent(m.width - 4)
	}
}

func BenchmarkSubagentLiveStreamFrame_LongHistory(b *testing.B) {
	m := benchmarkTranscriptModel(2000)
	m.entries = append([]TranscriptEntry{{
		ID: "subagent-bench", Kind: KindSubagent, AgentID: "bench", AgentName: "benchmark", SubagentRunning: true, SubagentExpanded: true,
	}}, m.entries...)
	m.run.processing = true
	m.view.invalidateBlocks()
	m.refreshViewportContent()
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		m.upsertSubagentStream(core.Event{
			AgentID: "bench", AgentName: "benchmark",
			Stream: &core.ModelStreamEvent{Type: "text_delta", Delta: fmt.Sprintf("delta %d\n", index)},
		})
		m.refreshLiveContent(m.width - 4)
		_ = m.View()
	}
}
