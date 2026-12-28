package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/charmbracelet/x/ansi"
)

func TestToolVerbTensesAvoidDuplication(t *testing.T) {
	exitOne := 1
	cases := []struct {
		name        string
		entry       TranscriptEntry
		want        string
		forbid      []string
		explorePath bool
	}{
		{
			name:   "running command",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "go test ./...", ToolRunning: true},
			want:   "Running go test ./...",
			forbid: []string{"Running Ran"},
		},
		{
			name:  "finished command",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "go test ./..."},
			want:  "Ran go test ./...",
		},
		{
			name:  "failed command",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "go test ./...", ToolExitCode: &exitOne},
			want:  "Failed (exit 1) go test ./...",
		},
		{
			name:   "running mcp tool",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "mcp__engram__mem_search", ToolArgs: `{"query":"cache","limit":5}`, ToolRunning: true},
			want:   `Calling engram/mem_search · query="cache", limit=5`,
			forbid: []string{"Running Called", "mcp__"},
		},
		{
			name:   "finished mcp tool",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "mcp__engram__mem_search", ToolArgs: `{"query":"cache"}`},
			want:   `Called engram/mem_search · query="cache"`,
			forbid: []string{"mcp__"},
		},
		{
			name:   "running web search",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "web_search", ToolArgs: `{"query":"lune cache"}`, ToolRunning: true},
			want:   `Searching web "lune cache"`,
			forbid: []string{"Running Called", "Called Web search"},
		},
		{
			name:   "finished web fetch",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "web_fetch", ToolArgs: `{"url":"https://example.com/docs"}`},
			want:   "Fetched example.com/docs",
			forbid: []string{"Called Fetch"},
		},
		{
			name:   "finished delegate subagent",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "subagent", ToolArgs: `{"task":"Inspect files"}`},
			want:   "Delegated Inspect files",
			forbid: []string{"Called Delegate"},
		},
		{
			name:   "running command status",
			entry:  TranscriptEntry{Kind: KindTool, ToolName: "command_status", ToolArgs: `{"command_id":"1234567890abcdef","cursor":100}`, ToolRunning: true},
			want:   "Checking command 12345678 (cursor 100)",
			forbid: []string{"Running Called"},
		},
		{
			name:  "finished command stop",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "command_stop", ToolArgs: `{"command_id":"1234567890abcdef"}`},
			want:  "Stopped command 12345678",
		},
		{
			name:        "running read_file",
			entry:       TranscriptEntry{Kind: KindTool, ToolName: "read_file", ToolArgs: `{"path":"main.go"}`, ToolRunning: true},
			want:        "Reading main.go",
			forbid:      []string{"Running Read"},
			explorePath: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rendered string
			if tc.explorePath {
				rendered = ansi.Strip(renderRoundChildEntry(tc.entry, 120))
			} else {
				rendered = ansi.Strip(renderToolEntry(tc.entry, 120))
			}
			if !strings.Contains(rendered, tc.want) {
				t.Fatalf("got:\n%s\nwant substring: %q", rendered, tc.want)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(rendered, bad) {
					t.Fatalf("unexpected substring %q in:\n%s", bad, rendered)
				}
			}
		})
	}
}

func TestGenericToolSummaryPrioritizesKeysAndFiltersEmpties(t *testing.T) {
	summary := formatToolSummary("mcp__docs__search", `{
		"zzz": "tail",
		"empty": "",
		"tags": [],
		"query": "context compaction",
		"path": "core/internal/agentloop",
		"limit": 10,
		"extra": true
	}`, "")
	if !strings.HasPrefix(summary, `docs/search · query="context compaction", path="core/internal/agentloop", limit=10 +2 more`) {
		t.Fatalf("unexpected generic summary: %q", summary)
	}

	longQuery := formatToolSummary("custom_tool", `{"query":"`+strings.Repeat("a", 50)+`"}`, "")
	if strings.Contains(longQuery, strings.Repeat("a", 40)) || !strings.Contains(longQuery, "…") {
		t.Fatalf("long string value was not truncated: %q", longQuery)
	}
}

func TestMultilineBackgroundCommandAndWidthSafety(t *testing.T) {
	rawScript := "python3 -c 'import sys\nprint(1)\nprint(2)\n'"
	argsJSON, _ := json.Marshal(map[string]any{
		"command":    rawScript,
		"background": true,
	})
	entry := TranscriptEntry{
		Kind:           KindTool,
		ToolName:       "command",
		ToolCommand:    formatToolSummary("command", string(argsJSON), ""),
		ToolRawCommand: rawScript,
		ToolBackground: true,
		ToolDuration:   12 * time.Second,
		ToolOutput:     "started",
	}

	collapsed := ansi.Strip(renderToolEntry(entry, 80))
	if !strings.Contains(collapsed, "python3 -c 'import sys (+3 lines)") || !strings.Contains(collapsed, "[bg] (12s)") {
		t.Fatalf("expected multiline badge, [bg], and duration in collapsed header:\n%s", collapsed)
	}
	for _, line := range strings.Split(collapsed, "\n") {
		if w := ansi.StringWidth(line); w > 80 {
			t.Fatalf("line exceeded width 80 (%d): %q", w, line)
		}
	}

	// Long command with duration badge must stay on a single header line <= width.
	longCmd := TranscriptEntry{
		Kind:         KindTool,
		ToolName:     "command",
		ToolCommand:  strings.Repeat("arg-", 30),
		ToolDuration: 15 * time.Second,
		ToolOutput:   "ok",
	}
	renderedLong := ansi.Strip(renderToolEntry(longCmd, 60))
	headerLine := strings.Split(renderedLong, "\n")[0]
	if ansi.StringWidth(headerLine) > 60 || !strings.HasSuffix(headerLine, "(15s)") {
		t.Fatalf("long command header overflowed or lost duration (%d): %q", ansi.StringWidth(headerLine), headerLine)
	}

	// Expanding a multiline command reveals the raw script lines.
	entry.ToolExpanded = true
	expanded := ansi.Strip(renderToolEntry(entry, 80))
	if !strings.Contains(expanded, "print(1)") || !strings.Contains(expanded, "print(2)") {
		t.Fatalf("expanded multiline command did not show script body:\n%s", expanded)
	}
}

func TestTranscriptFromHistoryUnwrapsCommandOutputJSON(t *testing.T) {
	exitTwo := 2
	cmdOut, err := json.Marshal(publictool.CommandOutput{
		Command: publictool.CommandInfo{
			ID:         "cmd-1234",
			Command:    "go test ./...\necho done",
			Background: true,
			Status:     publictool.CommandFailed,
			ExitCode:   &exitTwo,
		},
		Output: "FAIL\texample/pkg",
	})
	if err != nil {
		t.Fatal(err)
	}

	history, err := json.Marshal([]map[string]any{
		{
			"type":      "function_call",
			"call_id":   "call-1",
			"name":      "command",
			"arguments": `{"command":"go test ./...\necho done","background":true}`,
		},
		{
			"type":    "function_call_output",
			"call_id": "call-1",
			"output":  string(cmdOut),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	items, err := (core.Session{History: history}).Timeline()
	if err != nil {
		t.Fatal(err)
	}
	if entry := transcriptEntries(items)[0]; entry.ToolFailed || entry.ToolExitCode != nil {
		t.Fatal("text alone supplied an exit")
	}
	items[1].Outcome = model.ToolOutcome{Kind: model.OutcomeFailure, CommandStatus: string(publictool.CommandFailed), ExitCode: &exitTwo}
	entries := transcriptEntries(items)
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	got := entries[0]
	if got.ToolOutput != "FAIL\texample/pkg" {
		t.Fatalf("ToolOutput = %q, want unwrapped stdout", got.ToolOutput)
	}
	if !got.ToolFailed || got.ToolExitCode == nil || *got.ToolExitCode != 2 || !got.ToolBackground {
		t.Fatalf("command metadata not restored: %+v", got)
	}
	if got.ToolCommand != "go test ./... (+1 lines)" || !strings.Contains(got.ToolRawCommand, "echo done") {
		t.Fatalf("command summary/raw mismatch: cmd=%q raw=%q", got.ToolCommand, got.ToolRawCommand)
	}
}

func TestOverallRoundContainmentAndSmartCollapsedSummary(t *testing.T) {
	exitOne := 1
	m := newTUIModel(nil, nil, "overall-containment")
	m.width = 120
	m.height = 35
	m.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "fix the bug"},
		{Kind: KindReasoning, Text: "checking files", ReasoningDuration: 2 * time.Second},
		{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read a.go", ToolOutput: "package a\nfunc a() {}"},
		{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read b.go", ToolOutput: "a.go:2:bug\nb.go:4:bug"},
		{Kind: KindTool, ToolName: "edit_file", ToolChanges: []publictool.FileChange{{Path: "internal/pkg/a.go", Added: 2, Removed: 1}}},
		{Kind: KindTool, ToolName: "command", ToolCommand: "go test ./...", ToolOutput: "ok\tpkg"},
		{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read missing.go", ToolFailed: true, ToolExitCode: &exitOne, ToolOutput: "open missing.go: no such file"},
	}
	m.updateLayout()

	// All contiguous tools & reasoning collapse into one round starting at index 1.
	starts := m.toolRoundStarts()
	if len(starts) != 1 || starts[0] != 1 {
		t.Fatalf("round starts = %v, want [1]", starts)
	}

	view := ansi.Strip(m.viewport.View())
	if !strings.Contains(view, "› Explored 3 files, edited 1 file, ran 1 command · a.go (+2 -1) (1 failed)") {
		t.Fatalf("expected multi-step collapsed summary with edited file highlights:\n%s", view)
	}
	if strings.Contains(view, "│ › Read a.go") || strings.Contains(view, "│ › Ran go test") {
		t.Fatalf("expected all steps collapsed when round is finished:\n%s", view)
	}

	// Single-step rounds collapse directly to specific content rather than generic "1 command".
	for _, tc := range []struct {
		name  string
		entry TranscriptEntry
		want  string
	}{
		{
			name:  "single command",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "go test ./...", ToolOutput: "ok"},
			want:  "Ran go test ./...",
		},
		{
			name:  "single edit",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "edit_file", ToolChanges: []publictool.FileChange{{Path: "a.go", Added: 1, Removed: 1}}},
			want:  "Edited a.go (+1 -1)",
		},
		{
			name:  "single read",
			entry: TranscriptEntry{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read go.mod", ToolOutput: "module lune"},
			want:  "Read go.mod · 1 line",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizeCollapsedToolRound([]TranscriptEntry{tc.entry}); got != tc.want {
				t.Fatalf("summarizeCollapsedToolRound = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExpandedRoundSpaciousSpacingAndNoLiveWindowing(t *testing.T) {
	// 1. Live rounds show all steps without collapsing >8 steps behind an "earlier steps" row.
	m := newTUIModel(nil, nil, "long-live-round")
	m.width = 110
	m.height = 55
	m.run.processing = true
	m.run.taskStartedAt = time.Now()
	m.entries = []TranscriptEntry{{Kind: KindUser, Text: "long task"}}
	for i := 1; i <= 12; i++ {
		m.entries = append(m.entries, TranscriptEntry{
			Kind:        KindTool,
			ToolName:    "read_file",
			ToolCommand: "Read file_" + string(rune('a'+i-1)) + ".go",
			ToolOutput:  "line1\nline2",
			ToolRunning: i == 12,
		})
	}
	m.updateLayout()

	liveView := ansi.Strip(m.viewport.View())
	if strings.Contains(liveView, "earlier steps") {
		t.Fatalf("did not expect earlier-steps placeholder in live round:\n%s", liveView)
	}
	if !strings.Contains(liveView, "file_a.go") || !strings.Contains(liveView, "file_d.go") || !strings.Contains(liveView, "file_l.go") {
		t.Fatalf("expected all 12 live steps visible:\n%s", liveView)
	}

	// Completing the task still auto-collapses the entire 12-step round into 1 bar.
	m.entries[12].ToolRunning = false
	m.run.processing = false
	m.view.invalidateBlocks()
	m.refreshViewportContent()
	finishedView := ansi.Strip(m.viewport.View())
	if !strings.Contains(finishedView, "› Explored 12 files") || strings.Contains(finishedView, "file_a.go") {
		t.Fatalf("expected completed 12-step round to auto-collapse to 1 summary bar:\n%s", finishedView)
	}

	// 2. Outer │ rail + Level-1 1-line tool drawers + spacious "│" spacers between Thought / narration / command / read_file
	// and before "⌃ Show less", while consecutive single-line explore steps stay grouped together.
	block, _ := renderExpandedToolRound([]TranscriptEntry{
		{Kind: KindReasoning, Text: "check", ReasoningDuration: time.Second},
		{Kind: KindAssistant, Text: "Checking version.", AssistantNarration: true},
		{Kind: KindTool, ToolName: "command", ToolCommand: "go version", ToolOutput: "go1.24"},
		{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read go.mod", ToolOutput: "module lune"},
		{Kind: KindTool, ToolName: "read_file", ToolCommand: "Read main.go", ToolOutput: "package main"},
	}, 0, false, 100)
	lines := strings.Split(ansi.Strip(block), "\n")
	wantOrder := []string{
		"⌄ ",
		"│ › Thought for 1s",
		"│",
		"│ • Checking version.",
		"│",
		"│ › Ran go version · 1 line",
		"│",
		"│ › Read go.mod · 1 line",
		"│ › Read main.go · 1 line",
		"│",
		"│ ⌃ Show less",
	}
	if len(lines) != len(wantOrder) {
		t.Fatalf("line count = %d, want %d:\n%s", len(lines), len(wantOrder), strings.Join(lines, "\n"))
	}
	for i, wantPrefix := range wantOrder {
		if wantPrefix == "│" {
			if lines[i] != "│" {
				t.Fatalf("line %d = %q, want spacer \"│\"", i, lines[i])
			}
		} else if !strings.HasPrefix(lines[i], wantPrefix) {
			t.Fatalf("line %d = %q, want prefix %q", i, lines[i], wantPrefix)
		}
	}

	// 3. Two-layer progressive disclosure & contrast: Read verb uses TextPrimary;
	// running and finished commands render as 1-line drawers until Level-2 click, failed uses TextMuted preview, expanded uses TextPrimary.
	th := activeTheme()
	readAction := styleToolAction("Read", false, false, false)
	if !strings.Contains(readAction, styleTextPrimary().Render("Read")) || strings.Contains(readAction, styleTextMuted().Render("Read")) {
		t.Fatalf("expected Read verb to use primary text contrast, got %q (primary=%q, muted=%q)", readAction, th.TextPrimary, th.TextMuted)
	}
	runningCmd := TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "echo hi", ToolOutput: "hello world", ToolRunning: true}
	if rendered := ansi.Strip(renderRoundChildEntry(runningCmd, 80)); !strings.Contains(rendered, "⠋ Running echo hi · 1 line") || strings.Contains(rendered, "hello world") {
		t.Fatalf("expected running command to stay a 1-line Level-1 drawer:\n%s", rendered)
	}
	failedCmd := TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "echo hi", ToolOutput: "hello world", ToolFailed: true}
	if rendered := renderRoundChildEntry(failedCmd, 80); !strings.Contains(rendered, styleTextMuted().Render("hello world")) {
		t.Fatalf("expected failed command preview output line to use TextMuted contrast:\n%s", rendered)
	}
	cmdEntry := TranscriptEntry{Kind: KindTool, ToolName: "command", ToolCommand: "echo hi", ToolOutput: "hello world"}
	if rendered := ansi.Strip(renderRoundChildEntry(cmdEntry, 80)); !strings.Contains(rendered, "› Ran echo hi · 1 line") || strings.Contains(rendered, "hello world") {
		t.Fatalf("expected finished command to stay a 1-line Level-1 drawer:\n%s", rendered)
	}
	cmdEntry.ToolExpanded = true
	if rendered := renderRoundChildEntry(cmdEntry, 80); !strings.Contains(rendered, styleTextPrimary().Render("hello world")) {
		t.Fatalf("expected Level-2 expanded tool output line to use TextPrimary contrast:\n%s", rendered)
	}

	// 4. Pinned working status stays out of transcriptLines and stays rendered in View().Content,
	// while live reasoning remains hidden from the transcript by default and roundLive survives mid-turn narration.
	m.run.processing = true
	m.run.runningExecution = "exec-stable"
	m.run.taskStartedAt = time.Now().Add(-5 * time.Second)
	m.run.currentReasoningText = "hidden live thought"
	m.run.appendStreamDelta("Working on next step.")
	m.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "run checks"},
		{Kind: KindTool, ExecutionID: "exec-stable", ToolName: "command", ToolCommand: "uname -a", ToolOutput: "linux"},
	}
	m.view.invalidateBlocks()
	m.updateLayout()
	if !m.roundLive(1, 2) {
		t.Fatal("expected active execution round to remain live during mid-turn narration")
	}
	transcriptText := ansi.Strip(strings.Join(m.view.transcriptLines, "\n"))
	if strings.Contains(transcriptText, "Esc interrupt") || strings.Contains(transcriptText, "hidden live thought") {
		t.Fatalf("working indicator and collapsed live reasoning must stay out of transcriptLines:\n%s", transcriptText)
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "Esc interrupt") {
		t.Fatalf("expected pinned working indicator in View().Content")
	}
}

func TestExploreSingleLineSummaryAndTruncationAwareFailurePreview(t *testing.T) {
	if got := formatExploreOutputSummary("read_file", "a\nb\n[next_start_line=3; more=true; line_truncated=false]"); got != "2+ lines" {
		t.Fatalf("read_file summary = %q, want 2+ lines", got)
	}
	if got := formatExploreOutputSummary("directory", "Directory is empty.\n[next_start_line=1; more=false; scan_limited=false; directory=true]"); got != "empty" {
		t.Fatalf("directory empty summary = %q, want empty", got)
	}
	if got := formatExploreOutputSummary("directory", "a.go\nb.go\nc.go\n[next_start_line=4; more=false; scan_limited=false; directory=true]"); got != "3 entries" {
		t.Fatalf("directory summary = %q, want 3 entries", got)
	}
	for sample, want := range map[string]string{"Loaded mp3 audio (2048 bytes) from a.": "mp3, 2 KB", "Loaded mp4 video (2048 bytes) from v.": "mp4, 2 KB"} {
		if got := formatExploreOutputSummary("read_file", sample); got != want {
			t.Fatalf("media summary %q, want %q", got, want)
		}
	}
	if got := formatExploreOutputSummary("read_file", "Loaded png image (2048 bytes) from shot.png."); got != "png, 2 KB" {
		t.Fatalf("read_file summary = %q, want png, 2 KB", got)
	}

	exitOne := 1
	truncatedFailure := TranscriptEntry{
		Kind:         KindTool,
		ToolName:     "command",
		ToolCommand:  "go test ./...",
		ToolExitCode: &exitOne,
		ToolOutput: strings.Join([]string{
			"ok  pkg1",
			"ok  pkg2",
			"real_err_1: bad call",
			"real_err_2: missing symbol",
			"FAIL pkg3",
			"",
			"Warning: truncated output (original ~1200 tokens, 4 KB)",
			"[Showing lines 100-105 of 105. Full output: /tmp/cmd.log]",
		}, "\n"),
	}

	collapsed := ansi.Strip(renderToolEntry(truncatedFailure, 100))
	if !strings.Contains(collapsed, "real_err_1: bad call") || !strings.Contains(collapsed, "FAIL pkg3") {
		t.Fatalf("collapsed truncated failure hid real error lines:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "Warning: truncated output") || strings.Contains(collapsed, "Full output:") {
		t.Fatalf("collapsed preview should hide raw truncation banner in favor of real errors:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "+ 2 lines · truncated · click to expand (/detail)") {
		t.Fatalf("collapsed preview missing truncated expand hint:\n%s", collapsed)
	}

	truncatedFailure.ToolExpanded = true
	expanded := ansi.Strip(renderToolEntry(truncatedFailure, 100))
	if !strings.Contains(expanded, "Full output: /tmp/cmd.log") {
		t.Fatalf("expanded failure should preserve Full output spill path:\n%s", expanded)
	}
}

func TestMidTurnNarrationAndReasoningContainedInSingleRound(t *testing.T) {
	// 1. Multi-step turn: reasoning + narrations + commands collapse into ONE round, leaving only the final conclusion outside.
	m := newTUIModel(nil, nil, "narration-round-containment")
	m.width = 100
	m.height = 40
	m.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "install python 3.13"},
		{Kind: KindReasoning, Text: "Internal reasoning 1", ReasoningDuration: 2 * time.Second},
		{Kind: KindAssistant, Text: "Checking architecture first.", AssistantNarration: true},
		{Kind: KindTool, ToolName: "command", ToolCommand: "uname -m", ToolOutput: "x86_64"},
		{Kind: KindReasoning, Text: "Internal reasoning 2", ReasoningDuration: 3 * time.Second},
		{Kind: KindAssistant, Text: "Downloading standalone build.", AssistantNarration: true},
		{Kind: KindTool, ToolName: "command", ToolCommand: "curl -LO https://example.invalid/py.tar.gz", ToolOutput: "done"},
		{Kind: KindAssistant, Text: "Done. Dedicated Python 3.13 is ready.", TurnDuration: 12 * time.Second},
	}
	m.updateLayout()

	starts := m.toolRoundStarts()
	if len(starts) != 1 || starts[0] != 1 {
		t.Fatalf("expected all pre-conclusion steps in one round starting at 1, got %v", starts)
	}

	collapsedView := ansi.Strip(m.viewport.View())
	if !strings.Contains(collapsedView, "› Ran 2 commands") || !strings.Contains(collapsedView, "Done. Dedicated Python 3.13 is ready.") {
		t.Fatalf("expected collapsed summary bar and visible final conclusion:\n%s", collapsedView)
	}
	if strings.Contains(collapsedView, "Checking architecture first.") ||
		strings.Contains(collapsedView, "Downloading standalone build.") ||
		strings.Contains(collapsedView, "uname -m") ||
		strings.Contains(collapsedView, "Internal reasoning") {
		t.Fatalf("expected mid-turn narrations, commands, and reasoning to be collapsed inside the round:\n%s", collapsedView)
	}

	// Expanding the round reveals Thought (collapsed by default), mid-turn narrations, and commands together.
	m.toggleRoundExpansion(1)
	m.view.invalidateBlocks()
	m.refreshViewportContent()
	expandedView := ansi.Strip(m.viewport.View())
	if !strings.Contains(expandedView, "│ › Thought for 2s") ||
		!strings.Contains(expandedView, "│ • Checking architecture first.") ||
		!strings.Contains(expandedView, "│ › Ran uname -m · 1 line") ||
		!strings.Contains(expandedView, "│ • Downloading standalone build.") ||
		!strings.Contains(expandedView, "│ › Ran curl -LO https://example.invalid/py.tar.gz · 1 line") {
		t.Fatalf("expected expanded round to contain collapsed Thought, narrations, and 1-line command drawers:\n%s", expandedView)
	}
	if strings.Contains(expandedView, "Internal reasoning 1") || strings.Contains(expandedView, "Internal reasoning 2") {
		t.Fatalf("expected Thought children to stay collapsed by default until clicked:\n%s", expandedView)
	}

	// /thought expands the latest Thought child body inside the open round.
	_, _ = m.toggleReasoningExpansion()
	thoughtExpandedView := ansi.Strip(m.viewport.View())
	if !m.entries[4].ReasoningExpanded || !strings.Contains(thoughtExpandedView, "│ ⌄ Thought for 3s") || !strings.Contains(thoughtExpandedView, "Internal reasoning 2") {
		t.Fatalf("expected /thought to expand reasoning child body:\n%s", thoughtExpandedView)
	}

	// 2. Narration + single command keeps the specific single-command collapsed summary.
	single := newTUIModel(nil, nil, "narration-single-cmd")
	single.width = 100
	single.height = 30
	single.entries = []TranscriptEntry{
		{Kind: KindUser, Text: "check git status"},
		{Kind: KindAssistant, Text: "Checking working tree status.", AssistantNarration: true},
		{Kind: KindTool, ToolName: "command", ToolCommand: "git status", ToolOutput: "clean"},
		{Kind: KindAssistant, Text: "Working tree is clean."},
	}
	single.updateLayout()
	singleView := ansi.Strip(single.viewport.View())
	if !strings.Contains(singleView, "› Ran git status") || !strings.Contains(singleView, "Working tree is clean.") || strings.Contains(singleView, "Checking working tree status.") {
		t.Fatalf("expected narration + single command to collapse to specific summary bar:\n%s", singleView)
	}

	// 3. History replay marks ONLY mid-turn narration before tool calls as AssistantNarration=true.
	historyJSON, err := json.Marshal([]map[string]any{
		{"type": "message", "role": "user", "content": "turn 1"},
		{"type": "message", "role": "assistant", "content": "turn 1 final answer"},
		{"type": "message", "role": "user", "content": "turn 2"},
		{"type": "message", "role": "assistant", "content": "checking files first"},
		{"type": "function_call", "call_id": "c1", "name": "read_file", "arguments": `{"path":"a.go"}`},
		{"type": "function_call_output", "call_id": "c1", "output": "package a"},
		{"type": "message", "role": "assistant", "content": "turn 2 final answer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	restored := transcriptFromHistory(historyJSON)
	if len(restored) != 6 {
		t.Fatalf("restored entries = %d, want 6", len(restored))
	}
	if restored[1].AssistantNarration {
		t.Fatal("previous turn final answer must not be marked AssistantNarration")
	}
	if !restored[3].AssistantNarration || !isRoundMember(restored, 3) {
		t.Fatal("mid-turn narration preceding tool call must be marked AssistantNarration")
	}
	if restored[5].AssistantNarration || isRoundMember(restored, 5) {
		t.Fatal("final assistant conclusion must stay outside the round")
	}
}

func TestManagedCommandHistoryWithoutEchoedCommand(t *testing.T) {
	var history []map[string]any
	exit := 1
	for i, name := range []string{"command", "command_status", "command_stop"} {
		args := `{"command_id":"job"}`
		info := publictool.CommandInfo{ID: "job", Command: "echo sample", Background: true, Status: publictool.CommandRunning}
		if i == 0 {
			args = `{"command":"echo sample","background":true}`
		}
		if i == 2 {
			info.Status = publictool.CommandFailed
			info.ExitCode = &exit
		}
		page, _, _ := publictool.BudgetManagedCommandOutput(t.Context(), publictool.CommandOutput{Command: info, Output: "sample"}, publictool.OutputLimit{}, false)
		history = append(history, map[string]any{"type": "function_call", "call_id": name, "name": name, "arguments": args},
			map[string]any{"type": "function_call_output", "call_id": name, "output": string(page)})
	}
	raw, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	items, err := (core.Session{History: raw}).Timeline()
	if err != nil {
		t.Fatal(err)
	}
	items[5].Outcome = model.ToolOutcome{Kind: model.OutcomeFailure, CommandStatus: string(publictool.CommandFailed), ExitCode: &exit}
	entries := transcriptEntries(items)
	if len(entries) != 3 {
		t.Fatalf("entries=%d", len(entries))
	}
	for _, entry := range entries {
		if entry.ToolCommand != "echo sample" || entry.ToolOutput != "sample" || !entry.ToolBackground {
			t.Fatalf("lost command details: %+v", entry)
		}
	}
	if !entries[2].ToolFailed || entries[2].ToolExitCode == nil || *entries[2].ToolExitCode != exit {
		t.Fatal("lost exit status")
	}
}
