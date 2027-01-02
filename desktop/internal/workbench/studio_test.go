package workbench

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func TestDockMoveIsExclusive(t *testing.T) {
	var d dockLayout
	d.place("files", 0, "")
	d.place("changes", 0, "files")
	d.place("terminal", 1, "")
	if !slices.Equal(d.Panes[0].Tabs, []string{"changes", "files"}) || d.Panes[1].Active != "terminal" {
		t.Fatal(d)
	}
	d.place("files", 1, "terminal")
	if d.current() != "changes" || !slices.Equal(d.Panes[1].Tabs, []string{"files", "terminal"}) {
		t.Fatal(d)
	}
	d.remove("changes")
	d.compact()
	if d.current() != "files" || len(d.Panes[1].Tabs) > 0 {
		t.Fatal(d)
	}
}

func TestTrajectoryRetainedCallsAndNavigation(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set("fixture")
	w.ready.Set(true)
	w.selected.Set("one")
	v := &client.View{Entries: []client.Entry{{ID: "call", ExecutionID: "e", InvocationID: "inv"}}}
	req := client.UsageRecord{ExecutionID: "e", RequestID: "req", Model: "fixture", Available: true}
	req.Timing.StartedAtMs = 120
	req.Timing.RequestDurationMs = 100
	v.Session.UsageRequests = []client.UsageRecord{req}
	w.view.Set(v)
	w.rows.Set([]*message{{key: "a", role: "user", execution: "e", text: ui.NewSignal("Question"), done: ui.NewSignal(true)}, {key: "b", role: "tools", execution: "e", tools: []*toolCall{{id: "call", name: "read_file", output: "Hello"}}}, {key: "c", role: "assistant", execution: "e", streamID: "e:reply:req:1", text: ui.NewSignal("Answer"), done: ui.NewSignal(true)}})
	events := []client.TraceEvent{{Kind: "task_started", Execution: "e", At: 100}, {Kind: "tool_finished", Execution: "e", Invocation: "inv", At: 321, Duration: 33}, {Kind: "tool_finished", Execution: "other", Invocation: "inv", At: 999, Duration: 777}, {Kind: "task_finished", Execution: "e", At: 410, Status: "completed"}}
	var log traceLog
	log.appendPage(events)
	w.studio.trace.log.Set(log)
	turns := projectTrace(w.rows.Peek(), v, log)
	if len(turns) != 1 || turns[0].duration() != 310 || len(turns[0].steps) != 4 || turns[0].steps[1].ms != 33 || turns[0].steps[2].ms != 100 {
		t.Fatal(turns)
	}
	tt := ui.NewTester(w.View, 1320, 820)
	defer tt.Close()
	tt.Frame()
	if err := tt.Click("Trajectory"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if !slices.Contains(tt.Texts(), "read_file") {
		t.Fatal(tt.Texts())
	}
	if err := tt.Click("Collapse all"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if slices.Contains(tt.Texts(), "read_file") {
		t.Fatal("collapse retained tool rows")
	}
	if err := tt.Click("Expand all"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("User Question"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !slices.Contains(tt.Texts(), "\nHello") {
		t.Error("closing one step collapsed a different tool's details", tt.Texts())
	}
	tt.Key(ui.Cmd, ui.KeyF)
	tt.Type("Hello")
	tt.Frame()
	if !slices.Contains(tt.Texts(), "read_file") || slices.Contains(tt.Texts(), "Answer") {
		t.Fatal("search did not filter by tool output", tt.Texts())
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyT)
	tt.Frame()
	if w.studio.trajectory.Peek() {
		t.Fatal("shortcut did not return to chat")
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyT)
	tt.Frame()
	if w.studio.trace.query.Peek() != "Hello" || !slices.Contains(tt.Texts(), "\nHello") {
		t.Fatal("lost filter or open details after switching tabs")
	}
	if err := tt.Click("Chat"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if w.studio.trajectory.Peek() {
		t.Fatal("failed to return to conversation")
	}
}

func TestWorkspaceRetainsLiveTerminal(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	if os.Getenv("MYGO_GHOSTTY_VT") == "" {
		t.Skip("requires terminal renderer")
	}
	other := filepath.Join(svc.Home, "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("draft A")
	w.openPanel("files")
	w.openPanel("terminal")
	tt.Advance(time.Second)
	shell := w.activeShell.Peek()
	if shell == nil {
		t.Fatal("terminal not created", w.notice.Peek())
	}
	w.moveTab("terminal", 1, "")
	tt.Frame()
	w.open(other)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.target.dir == other })
	if w.activeShell.Peek() != nil || w.input.Peek() != "" || w.panel.Peek() != "" {
		t.Fatal("workspace state leaked")
	}
	select {
	case <-shell.term.Done():
		t.Fatal("workspace change stopped the PTY")
	default:
	}
	w.open(svc.Workspace)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.target.dir == svc.Workspace })
	if w.activeShell.Peek() != shell || w.studio.dock.Peek().Panes[1].Active != "terminal" || w.input.Peek() != "draft A" {
		t.Fatal("workspace state did not survive")
	}
	if parked := w.tools(); len(parked.shells) != 0 || parked.active != nil || parked.split != (terminalPair{}) {
		t.Fatal("restored terminal still retained by parked workspace")
	}
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	w.releaseTools(svc.Workspace)
	select {
	case <-shell.term.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("closing workspace left PTY running")
	}
}

func TestWorkspaceReturnsToUnsubmittedDraft(t *testing.T) {
	other := t.TempDir()
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	var saved client.Session
	if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": true}, &saved); err != nil {
		t.Fatal(err)
	}
	w.selectSession(saved.ID)
	waitUI(t, w, tt, func() bool { return w.ready.Peek() && w.view.Peek() != nil })
	w.input.Set("existing conversation")
	w.newSession()
	w.input.Set("unsent draft")
	w.task.plan.Set(true)
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	if w.input.Peek() != "" {
		t.Fatal("draft escaped its workspace")
	}
	w.open(svc.Workspace)
	waitUI(t, w, tt, w.canSubmit)
	if w.selected.Peek() != "" || w.input.Peek() != "unsent draft" || !w.task.plan.Peek() {
		t.Fatal("switching back picked a saved session instead of the new draft")
	}
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	w.openSession(svc.Workspace, saved.ID)
	waitUI(t, w, tt, w.canSubmit)
	if w.selected.Peek() != saved.ID || w.input.Peek() != "existing conversation" || w.task.plan.Peek() {
		t.Fatal("explicit selection did not override the saved draft")
	}
}

func TestWorkspaceReturnsToFilePreview(t *testing.T) {
	other := t.TempDir()
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	file := filepath.Join(svc.Workspace, "notes.txt")
	if err := os.WriteFile(file, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	w.openPanel("files")
	w.tree.filter.Set("note")
	w.previewFile("notes.txt")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	if w.tree.file.Peek() != "" || w.tree.preview.Peek() != nil || w.tree.filter.Peek() != "" {
		t.Fatal("preview crossed workspace boundary")
	}
	if err := os.WriteFile(file, []byte("after"), 0600); err != nil {
		t.Fatal(err)
	}
	w.open(svc.Workspace)
	waitUI(t, w, tt, w.canSubmit)
	if w.tree.file.Peek() != "notes.txt" || w.tree.filter.Peek() != "note" {
		t.Fatal("lost preview selection or filter")
	}
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	if w.tree.preview.Peek().Buffer.String() != "after" {
		t.Fatal("restored stale file contents")
	}
}

func TestQuickWindowAlwaysShowsComposer(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set("fixture")
	w.selected.Set("session")
	w.ready.Set(true)
	w.studio.trajectory.Set(true)
	tt := ui.NewTester(w.View, 1320, 820)
	defer tt.Close()
	for _, maximize := range []bool{false, true} {
		if maximize {
			w.activateTab("agents")
			w.studio.maximized.Set(true)
		}
		tt.Frame()
		w.desktop.quick.Set(true)
		tt.Resize(440, 440)
		tt.Advance(time.Second)
		if err := tt.Focus("Message"); err != nil {
			t.Fatal("quick window lost the composer", err)
		}
		w.desktop.quick.Set(false)
		tt.Resize(1320, 820)
		tt.Advance(time.Second)
		if !w.studio.trajectory.Peek() || w.studio.maximized.Peek() != maximize {
			t.Fatal("quick window changed the workspace layout")
		}
	}
}

func TestTraceTimingAndLiveText(t *testing.T) {
	var log traceLog
	log.appendPage([]client.TraceEvent{{Execution: "e", Kind: "task_started", At: 100}, {Execution: "e", Kind: "task_finished", Status: "paused", At: 120}})
	log.appendPage([]client.TraceEvent{{Execution: "e", Kind: "task_started", At: 300}})
	if task := log.tasks["e"]; task.status != "running" || task.duration() != 0 {
		t.Fatalf("stale pause after resume: %+v", task)
	}
	log.appendPage([]client.TraceEvent{{Execution: "e", Kind: "task_finished", At: 320, Status: "completed"}})
	text := ui.NewSignal("start")
	rows := []*message{{key: "reply", execution: "e", role: "assistant", text: text}}
	turns := projectTrace(rows, &client.View{}, log)
	text.Set("streaming reply")
	if len(turns) != 1 || turns[0].duration() != 220 || turns[0].steps[0].caption() != "streaming reply" || !turns[0].steps[0].matches("streaming") {
		t.Fatal("projection lost timing or live updates")
	}
}

func TestTrajectoryScalePreservesParallelIntervals(t *testing.T) {
	r := turn{taskTiming: taskTiming{start: 100, end: 800}, steps: []step{
		{at: 500, ms: 100}, {at: 150, ms: 100}, {at: 180, ms: 130}, {at: 190, ms: 10}, {ms: 90}, {at: 490}, {at: 50, ms: 5},
	}}
	for _, tc := range []struct {
		scale traceScale
		want  []traceBar
	}{
		{wallTime, []traceBar{{450, 100, 750}, {100, 100, 750}, {130, 130, 750}, {140, 10, 750}, {}, {}, {0, 5, 750}}},
		{activeTime, []traceBar{{165, 100, 265}, {5, 100, 265}, {35, 130, 265}, {45, 10, 265}, {}, {}, {0, 5, 265}}},
		{equalWidth, []traceBar{{4, 1, 5}, {1, 1, 5}, {2, 1, 5}, {3, 1, 5}, {}, {}, {0, 1, 5}}},
	} {
		bars, active := r.timeline(tc.scale)
		if !slices.Equal(bars, tc.want) || active != 265 || r.duration() != 700 {
			t.Fatalf("scale=%d active=%d bars=%v", tc.scale, active, bars)
		}
	}
}

func TestTraceLayerControlsAndChatJump(t *testing.T) {
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set("test")
	w.selected.Set("one")
	w.draftKey = "test"
	call := &toolCall{id: "call", invocation: "i", name: "read_file", output: "trace-output"}
	rows := []*message{{key: "q", execution: "e", role: "user", text: ui.NewSignal("verify"), done: ui.NewSignal(true)}, {key: "tool", execution: "e", role: "tools", tools: []*toolCall{call}}}
	w.rows.Set(rows)
	w.view.Set(&client.View{Entries: []client.Entry{{ID: "call", ExecutionID: "e", InvocationID: "i"}}})
	var log traceLog
	log.appendPage([]client.TraceEvent{{Execution: "e", Kind: "tool_finished", Invocation: "i", Duration: 79, At: 989}})
	w.studio.trace.log.Set(log)
	tt := ui.NewTester(w.View, 1220, 760)
	defer tt.Close()
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
		tt.Advance(300 * time.Millisecond)
	}
	tt.Frame()
	click("1 tool calls")
	if !slices.Contains(tt.Texts(), "79ms") {
		t.Fatal("chat timing differs from trajectory")
	}
	click("Show tool in trajectory")
	if !w.studio.trajectory.Peek() || !slices.Contains(tt.Texts(), "\ntrace-output") {
		t.Fatal("did not reveal exact tool detail")
	}
	click("Step details")
	click("Tool inputs and outputs")
	if slices.Contains(tt.Texts(), "\ntrace-output") || !slices.Contains(tt.Texts(), "read_file") {
		t.Fatal("hiding inputs lost call")
	}
	click("Timeline scale")
	click("Hide idle gaps")
	if w.studio.trace.scale.Peek() != activeTime {
		t.Fatal("scale change lost")
	}
}

func TestDetachedWindowBoundsAfterDisplayChange(t *testing.T) {
	area := mygo.Rectangle{X: -1440, Y: -120, Width: 1440, Height: 850}
	for _, tc := range []struct{ before, want mygo.Rectangle }{
		{mygo.Rectangle{X: 2000, Y: 900, Width: 660, Height: 520}, mygo.Rectangle{X: -660, Y: 210, Width: 660, Height: 520}},
		{mygo.Rectangle{X: -2900, Y: -1030, Width: 2800, Height: 1800}, area},
		{mygo.Rectangle{X: -400, Y: 30, Width: 150, Height: 70}, mygo.Rectangle{X: -400, Y: 30, Width: 340, Height: 260}},
	} {
		got := fitBounds(tc.before, area, 340, 260)
		if got != tc.want || fitBounds(got, area, 340, 260) != got {
			t.Fatal(tc, got)
		}
	}
	b := mygo.Rectangle{X: 4, Y: 7, Width: 600, Height: 320}
	if fitBounds(b, mygo.Rectangle{}, 340, 260) != b {
		t.Fatal("empty monitor list destroyed bounds")
	}
}

func TestPanelKeyboardNavigation(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	w.openPanel("changes")
	tt.Frame()
	tt.Key(ui.Cmd|ui.Shift, ui.KeyBracketRight)
	tt.Frame()
	if w.panel.Peek() != "files" {
		t.Fatal("next panel", w.panel.Peek())
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyBracketLeft)
	tt.Frame()
	if w.panel.Peek() != "changes" {
		t.Fatal("previous panel", w.panel.Peek())
	}
	if err := tt.Click("Tab actions"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(200 * time.Millisecond)
	if err := tt.Click("Move left"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !slices.Equal(w.studio.dock.Peek().Panes[0].Tabs, []string{"changes", "files"}) {
		t.Fatal("lost or duplicated moved panel")
	}
}

func TestLeavingWorkspaceReleasesTransientSessionState(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("unsent")
	w.byCall = map[string]*message{"row": {key: "tool"}}
	w.stream = &answer{}
	w.subscription = &client.Subscription{}
	w.task.afterJoin = func() { t.Fatal("orphaned callback") }
	key := w.draftKey
	link := w.link
	w.disclosureState("tool")
	w.leave()
	w.reading.saved[key] = position{key: "row"}
	w.reading.saved["another"] = position{key: "other"}
	w.releaseTools(svc.Workspace)
	if len(w.studio.folds) != 0 || len(w.reading.saved) != 1 || w.reading.saved["another"].key != "other" {
		t.Fatal("workspace view state was not released by scope")
	}
	if link.Err() == nil || w.stream != nil || w.byCall != nil || w.subscription != nil || w.task.afterJoin != nil {
		t.Fatal("session state retained after leaving")
	}
	if w.drafts[key].text != "unsent" {
		t.Fatal("draft lost on leave")
	}
}

func TestStartupTimingWaitsForTypedInput(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
	var events []string
	w.StartupTiming = func(event string) { events = append(events, event) }
	w.StartupDial = client.StartLocal(svc.Core, svc.Workspace)
	tt := ui.NewTester(w.View, 1240, 840)
	defer tt.Close()
	defer w.Close()
	waitUI(t, w, tt, func() bool { return slices.Contains(events, "composer_ready") })
	if w.StartupDial != nil || !slices.Contains(events, "workspace") {
		t.Fatal(events)
	}
	w.input.Set("restored from disk")
	tt.Frame()
	if slices.Contains(events, "input_frame") {
		t.Fatal("automatic restoration counted as input")
	}
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Type("字")
	tt.Frame()
	tt.Type("符")
	tt.Frame()
	if !slices.Equal(events, []string{"view_start", "view_built", "first_frame", "workspace", "composer_ready", "input_changed", "input_frame"}) {
		t.Fatal(events)
	}
	first := w.peer
	first.Close()
	waitUI(t, w, tt, func() bool {
		return w.ready.Peek() && w.peer != nil && w.peer != first && w.peer.Local() != nil && w.link.Err() == nil
	})
}

func TestRuntimeStateContract(t *testing.T) {
	data, err := os.ReadFile("../../../scripts/testdata/runtime-state.json")
	var cases []json.RawMessage
	if err != nil || json.Unmarshal(data, &cases) != nil || len(cases) == 0 {
		t.Fatal("runtime cases", err)
	}
	win := New(platform.Bundle{}, "test", "")
	defer win.Close()
	for _, raw := range cases {
		var tc struct {
			Name    string
			Pending bool
		}
		var view client.View
		if json.Unmarshal(raw, &tc) != nil || json.Unmarshal(raw, &view.State) != nil {
			t.Fatal("invalid runtime state")
		}
		win.view.Set(&view)
		if win.busy() != tc.Pending {
			t.Error(tc.Name)
		}
	}
}
