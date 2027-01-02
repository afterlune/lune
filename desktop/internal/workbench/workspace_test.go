package workbench

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
)

func TestWorkspacePathAndPalette(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	dir := filepath.Join(svc.Home, "资料 project")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "预算.txt"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	first := w.target.dir
	w.openPath()
	tt.Advance(300 * time.Millisecond)
	if err := tt.Focus("Workspace path"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type("relative")
	tt.Key(0, ui.KeyEnter)
	if w.task.errorText.Peek() == "" || w.target.dir != first {
		t.Fatal("invalid path switched workspace")
	}
	tt.Key(ui.Cmd, ui.KeyA)
	tt.Type(dir)
	tt.Key(0, ui.KeyEnter)
	waitUI(t, w, tt, func() bool { return w.target.dir == dir && w.canSubmit() })
	tt.Key(ui.Cmd, ui.KeyK)
	tt.Advance(300 * time.Millisecond)
	tt.Type("预算")
	waitUI(t, w, tt, func() bool { return w.tree.index.Peek() != nil })
	tt.Key(0, ui.KeyEnter)
	waitUI(t, w, tt, func() bool { return w.panel.Peek() == "files" && w.tree.preview.Peek() != nil })
	if w.tree.file.Peek() != "预算.txt" {
		t.Fatal("incorrect palette target")
	}
	if len(w.paletteItems("/files")) != 1 {
		t.Fatal("slash command mixed with navigation")
	}
	w.openSession(first, "")
	waitUI(t, w, tt, func() bool { return w.target.dir == first && w.canSubmit() })
	if w.selected.Peek() != "" || w.tree.index.Peek() != nil {
		t.Fatal("new draft inherited another workspace's state")
	}
}

func TestReviewDraftAndHandoff(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := int(calls.Add(1))
		messageReply(w, step, "Verified report.")
	}))
	t.Cleanup(model.Close)
	svc := testservice.Start(t, model.URL)
	if err := exec.Command("git", "init", "-q", svc.Workspace).Run(); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(svc.Workspace, "note.md")
	if err := os.WriteFile(filename, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	waitUI(t, w, tt, func() bool { return len(w.tree.entries.Peek()) > 0 })
	if err := tt.Click("note.md"); err != nil {
		t.Fatal(err, tt.Texts())
	}
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	if w.tree.preview.Peek().ReadOnly {
		t.Fatal("local editor is read-only")
	}
	w.panel.Set("")
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Type("Read @no")
	waitUI(t, w, tt, func() bool { return len(w.tree.matches.Peek()) > 0 })
	tt.Key(0, ui.KeyTab)
	waitUI(t, w, tt, func() bool { return w.input.Peek() == "Read @note.md " })
	review := func() {
		t.Helper()
		w.analyze("review", "")
		waitUI(t, w, tt, func() bool {
			v := w.view.Peek()
			return w.canSubmit() && v != nil && v.Session.Analysis != nil && v.LastResult.Status == "completed"
		})
		w.report()
		waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil })
	}
	review()
	if w.view.Peek().Session.Analysis.SourceSessionID != "" {
		t.Fatal("draft created a source")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, "Apply in source"); ok {
		t.Fatal("draft can apply")
	}
	waitUI(t, w, tt, func() bool { return len(w.sessions.Peek()) == 1 })
	if err := tt.Click("Return only"); err != nil {
		t.Fatal(err)
	}
	if w.selected.Peek() != "" || w.input.Peek() != "Read @note.md " {
		t.Fatal("draft not restored")
	}
	w.send()
	waitUI(t, w, tt, func() bool {
		return w.canSubmit() && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed"
	})
	source := w.selected.Peek()
	original := w.view.Peek().LastResult.ExecutionID
	review()
	// After a dropped reply, the receipt belongs to the destination.
	// The report itself is a different session.
	pending := client.Reference{Source: source, ID: client.ID(), Action: "analysis.apply"}
	w.record(client.Receipt{Reference: pending, Status: "unknown"})
	tt.Frame()
	if b, ok := tt.AccessByRole(ui.RoleButton, "Apply in source"); !ok || !b.Disabled || !w.canSubmit() {
		t.Fatal("unsettled source must block applying the report only")
	}
	w.submit("analysis.apply", source, client.Params{"sessionId": w.selected.Peek()})
	if w.sending.Peek() {
		t.Fatal("created a new submission with an outstanding handoff")
	}
	w.removeReceipt(pending.ID)
	tt.Frame()
	if err := tt.Click("Apply in source"); err != nil {
		t.Fatal(err, tt.Texts())
	}
	waitUI(t, w, tt, func() bool {
		return w.selected.Peek() == source && w.canSubmit() && w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" && w.view.Peek().LastResult.ExecutionID != original
	})
	if calls.Load() != 4 {
		t.Fatalf("unexpected requests %d", calls.Load())
	}
	w.analyze("diagnosis", "")
	waitUI(t, w, tt, func() bool {
		return w.view.Peek() != nil && w.view.Peek().Session.Analysis != nil && w.view.Peek().Session.Analysis.Kind == "diagnosis" && w.view.Peek().LastResult.Status == "completed"
	})
	if w.view.Peek().Session.Analysis.SourceSessionID != source {
		t.Fatal("diagnosis lost source")
	}
}

func TestChangePaginationAndCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The fixture runs only a built-in command. Keep developer toolchain
		// installations out of this disposable workspace's AppContainer ACLs.
		t.Setenv("PATH", filepath.Join(os.Getenv("SystemRoot"), "System32"))
	}
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step := int(calls.Add(1))
		if step == 1 {
			var output []client.Params
			for i := range 9 {
				args, _ := json.Marshal(client.Params{"path": fmt.Sprintf("file-%d.txt", i), "content": "Inserted text\n"})
				output = append(output, client.Params{"type": "function_call", "name": "write_file", "call_id": fmt.Sprintf("create-%d", i), "arguments": string(args)})
			}
			w.Header().Set("Content-Type", "text/event-stream")
			b, _ := json.Marshal(client.Params{"type": "response.completed", "response": client.Params{"status": "completed", "id": "write", "output": output}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		} else if step == 2 {
			// This fixture answers immediately after the command. Wait for
			// shell startup too, so the response is not a running receipt.
			toolReply(w, step, "command", client.Params{"command": "echo session-fixture", "yield_time_ms": 5000})
		} else {
			messageReply(w, step, "Done")
		}
	}))
	t.Cleanup(model.Close)
	svc := testservice.Start(t, model.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("Test the changes and commands")
	w.send()
	waitUI(t, w, tt, func() bool { return w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" })
	w.openPanel("changes")
	waitUI(t, w, tt, func() bool { return w.changes.Peek() != nil })
	if files := w.changes.Peek().Files; len(files) != 9 || files[8].Added != 1 {
		t.Fatalf("%d changes · %q", len(files), tt.Texts())
	}
	w.openPanel("commands")
	waitUI(t, w, tt, func() bool { return w.processes.page.Peek() != nil })
	page := w.processes.page.Peek()
	if !strings.Contains(page.Command.Text, "session-fixture") || page.Command.Active() {
		t.Fatal("wrong command status")
	}
	if !strings.Contains(page.Output, "session-fixture") {
		t.Fatalf("command did not produce its output: %q · %q", page.Output, page.Error)
	}
}

func TestTerminalTabs(t *testing.T) {
	if os.Getenv("MYGO_GHOSTTY_VT") == "" {
		t.Skip("set MYGO_GHOSTTY_VT to the bundled terminal library")
	}
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Key(ui.Cmd, ui.KeyBackquote)
	waitUI(t, w, tt, func() bool { return w.activeShell.Peek() != nil })
	first := w.activeShell.Peek()
	if !first.focused {
		t.Fatal("terminal shortcut left keyboard focus in the composer")
	}
	tt.Type("echo shell")
	if w.input.Peek() != "" {
		t.Fatal("terminal text reached the chat draft")
	}
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	tt.Compose("zhong", 5)
	w.ready.Set(false)
	tt.Frame()
	w.ready.Set(true)
	tt.Frame()
	tt.Compose("", 0)
	tt.Type("中文")
	if w.input.Peek() != "中文" || first.focused {
		t.Fatal("a background update moved typing to the terminal")
	}
	w.newShell(nil)
	second := w.activeShell.Peek()
	if second == nil || first == second {
		t.Fatal("no second terminal")
	}
	tt.Frame()
	w.openPanel("files")
	tt.Frame()
	w.openPanel("terminal")
	tt.Frame()
	if w.activeShell.Peek() != second || first.exited.Peek() || second.exited.Peek() {
		t.Fatal("changing panes lost a shell")
	}
	w.removeShell(second)
	if w.activeShell.Peek() != first {
		t.Fatal("wrong shell selected")
	}
	tt.Resize(780, 600)
	tt.Advance(100 * time.Millisecond)
	if !w.hideSidebar() {
		t.Fatal("narrow window must leave room for terminal")
	}
	if btn, ok := tt.AccessByRole(ui.RoleButton, "Hide panel"); !ok || btn.Disabled {
		t.Fatal("cannot close panel")
	}
	w.Close()
	for _, tab := range []*console{first, second} {
		select {
		case <-tab.term.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("terminal survived window")
		}
	}
}

func TestMatchPathsKeepsBestTwelveInStableOrder(t *testing.T) {
	files := []string{"a/资_料", "目录/旧资料"}
	for i := range 15 {
		files = append(files, fmt.Sprintf("目录/资料-%02d", i))
	}
	files = append(files, "资料.md", "资料.txt")
	want := append([]string{"资料.md", "资料.txt"}, files[2:12]...)
	if got := matchPaths(files, "资料"); !slices.Equal(got, want) {
		t.Fatalf("match order %v, want %v", got, want)
	}
	if got := matchPaths(files, ""); !slices.Equal(got, append([]string{"资料.md", "资料.txt"}, files[:10]...)) {
		t.Fatalf("empty query order %v", got)
	}
	if got := matchPaths([]string{"d/Re_ad", "sub/MyREADME", "Readme"}, "READ"); !slices.Equal(got, []string{"Readme", "sub/MyREADME", "d/Re_ad"}) {
		t.Fatal(got)
	}
}

func TestMentionAndCommandIdentity(t *testing.T) {
	if _, _, ok := mention("mail@example", 12); ok {
		t.Fatal("email interpreted as a path")
	}
	i, query, ok := mention("输入 @界面", 6)
	if !ok || i != 3 || query != "界面" {
		t.Fatal(i, query, ok)
	}
	if list := matchPaths([]string{"a/b/readme.md", "file.go", "read.go"}, "rdm"); len(list) != 1 || list[0] != "a/b/readme.md" {
		t.Fatal(list)
	}
	old := client.Command{ID: "one", Status: "exited"}
	if mergeCommand(old, client.Command{ID: "one", Status: "running"}).Active() {
		t.Fatal("stale list resurrected process")
	}
}

func TestManualLogPagingAndFollowing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux command fixture")
	}
	var step atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(step.Add(1))
		if n == 1 {
			toolReply(w, n, "command", client.Params{"command": "awk 'BEGIN { for(i=1; i<=1600; i++) printf \"%064d\\n\",i }'"})
			return
		}
		messageReply(w, n, "Done")
	}))
	t.Cleanup(server.Close)
	svc := testservice.Start(t, server.URL)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("Show a long output log")
	w.send()
	waitUI(t, w, tt, func() bool { return w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" })
	w.openPanel("commands")
	p := &w.processes
	waitUI(t, w, tt, func() bool { return p.page.Peek() != nil })
	page := p.page.Peek()
	if page.Cursor <= 0 || page.End < 90000 || !p.following.Peek() {
		t.Fatalf("missing tail %d–%d follow=%v", page.Cursor, page.End, p.following.Peek())
	}
	if err := tt.Click("Start"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return p.page.Peek().Cursor == 0 })
	if p.following.Peek() {
		t.Fatal("start should stop following")
	}
	if err := tt.Click("Next"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return p.page.Peek().Cursor > 0 })
	if err := tt.Click("Previous"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return p.page.Peek().Cursor == 0 })
	if err := tt.Click("Follow"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return p.page.Peek().Cursor > 0 && p.following.Peek() })
	tt.Frame()
	tt.Scroll(ui.Point{X: 970, Y: 637}, 0, -120)
	tt.Frame()
	tt.Frame()
	tt.Advance(100 * time.Millisecond)
	if p.following.Peek() {
		t.Fatal("manual scrolling did not pause following")
	}
}
