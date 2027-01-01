package workbench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

func TestResultsAndVerifiedUndo(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(r http.ResponseWriter, req *http.Request) {
		i := int(calls.Add(1))
		switch i {
		case 1:
			toolReply(r, i, "read_file", client.Params{"path": "note.md"})
		case 2:
			toolReply(r, i, "edit_file", client.Params{"path": "note.md", "edits": []client.Params{{"old_text": "original", "new_text": "changed"}}})
		default:
			messageReply(r, i, "[Notes](note.md)")
		}
	}))
	t.Cleanup(server.Close)
	svc := testservice.Start(t, server.URL)
	filename := filepath.Join(svc.Workspace, "note.md")
	if err := os.WriteFile(filename, []byte("original\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("update note")
	w.send()
	waitUI(t, w, tt, func() bool {
		v := w.view.Peek()
		return v != nil && (len(v.Pending) > 0 || v.LastResult.Status == "completed")
	})
	if v := w.view.Peek(); len(v.Pending) > 0 {
		if v.Pending[0].Approval == nil {
			t.Fatal("unexpected wait")
		}
		w.control("approval.resolve", client.Params{"id": v.Pending[0].Approval.ID, "decision": "allow_once"})
		waitUI(t, w, tt, func() bool { return w.view.Peek().LastResult.Status == "completed" })
	}
	if b, _ := os.ReadFile(filename); string(b) != "changed\r\n" {
		t.Fatalf("no edit: %q, %v", b, tt.Texts())
	}
	v := w.view.Peek()
	changes, err := loadTurnChanges(t.Context(), w.peer, v.Session.ID, v.LastResult.ExecutionID, false)
	if err != nil || len(changes.Files) != 1 || changes.Files[0].Path != "note.md" {
		t.Fatal(changes, err)
	}
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Undo…"); return ok })
	click := func(label string) {
		t.Helper()
		tt.Advance(300 * time.Millisecond)
		if err := tt.Click(label); err != nil {
			t.Fatal(label, err, tt.Texts())
		}
	}
	click("Undo…")
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Select file"); return ok })
	tt.Advance(300 * time.Millisecond)
	if bounds, ok := tt.Find("Change preview"); !ok || bounds.H < 250 || bounds.W < 300 {
		t.Fatalf("undo preview not visible: %+v", bounds)
	}
	click("Select file")
	click("Undo selected")
	click("Undo selected")
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil && w.dialog.Peek().title == "Results" })
	if b, _ := os.ReadFile(filename); string(b) != "original\r\n" {
		t.Fatalf("undo failed %q %v", b, tt.Texts())
	}
	if _, err := w.peer.Local().PreviewRestore(t.Context(), v.Session.ID, v.LastResult.ExecutionID, "note.md"); err == nil {
		t.Fatal("offered second undo")
	}
	if w.view.Peek().Revision != v.Revision || calls.Load() != 3 {
		t.Fatal("undo changed the conversation or ran the model")
	}
	w.dismiss()
	w.taskCenter()
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Open"); return ok })
}

func TestReferencesAndDeliveries(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	filename := filepath.Join(svc.Workspace, "a b.txt")
	if err := os.WriteFile(filename, []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	files := linkedFiles(t.Context(), w.peer.Workspace(), "[one](a%20b.txt) [two](a%20b.txt#L2) [remote](https://example.invalid) [outside](../other) [metadata](.git/config)")
	if len(files) != 1 || files[0].Path != "a b.txt" {
		t.Fatal(files)
	}
	w.openPanel("files")
	w.previewFile("a b.txt")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	d := w.tree.document("a b.txt")
	w.codeReference(d, d.name, 0, d.state.Buffer.Len())
	w.input.Set("Check this")
	if len(w.refs.Peek()) != 1 || !strings.Contains(composeText(w.input.Peek(), w.refs.Peek()), "first") {
		t.Fatal("missing reference")
	}
	if err := os.WriteFile(filename, []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w.send()
	waitUI(t, w, tt, func() bool { return !w.verifying.Peek() })
	if !w.refs.Peek()[0].Stale || w.selected.Peek() != "" {
		t.Fatal("accepted stale contents")
	}
	w.reloadReference(0, w.refs.Peek()[0])
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil })
	if w.refs.Peek()[0].Text != "changed\n" || w.refs.Peek()[0].Stale {
		t.Fatal("reference not refreshed")
	}
}

func TestIsolationDesktop(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	svc := testservice.Start(t, "http://127.0.0.1:1")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	file := filepath.Join(svc.Workspace, "note.md")
	if err := os.WriteFile(file, []byte("user"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "note.md"}, {"-c", "user.name=Fixture", "-c", "user.email=user@example.invalid", "commit", "-qm", "initial"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = svc.Workspace
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("editable task")
	w.task.plan.Set(true)
	w.isolations()
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("New isolated workspace"); return ok })
	if err := tt.Click("New isolated workspace"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool {
		return w.target.dir != svc.Workspace && w.canSubmit() && w.isolated.Peek() == svc.Workspace
	})
	if w.input.Peek() != "editable task" || !w.task.plan.Peek() || w.selected.Peek() != "" {
		t.Fatal("draft not transferred")
	}
	if err := os.WriteFile(filepath.Join(w.target.dir, "note.md"), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	w.isolations()
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Compare & apply"); return ok })
	if err := tt.Click("Compare & apply"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Select file"); return ok })
	tt.Advance(300 * time.Millisecond)
	if bounds, ok := tt.Find("Change preview"); !ok || bounds.H < 250 || bounds.W < 300 {
		t.Fatalf("worktree preview not visible: %+v", bounds)
	}
	for _, label := range []string{"Select file", "Apply selected", "Apply selected"} {
		tt.Advance(500 * time.Millisecond)
		if err := tt.Click(label); err != nil {
			t.Fatal(label, err, tt.Texts())
		}
	}
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil && w.dialog.Peek().title == "Results" })
	if b, _ := os.ReadFile(file); string(b) != "edited" {
		t.Fatal("not applied")
	}
	w.dismiss()
	trees, err := svc.Core.Isolations(t.Context())
	if err != nil || len(trees) != 1 {
		t.Fatal("missing checkouts", err)
	}
	if err := os.WriteFile(filepath.Join(trees[0].Tree, "note.md"), []byte("conflicting proposal"), 0600); err != nil {
		t.Fatal(err)
	}
	w.compareIsolation(trees[0])
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("Change preview"); return ok })
	if _, enabled := tt.Find("Select file"); enabled {
		t.Fatal("conflict offered one-click publication")
	}
	if b, _ := os.ReadFile(file); string(b) != "edited" {
		t.Fatal("preview overwrote source")
	}
}

type wrongChangePage struct{}

func (wrongChangePage) Call(_ context.Context, _ string, _ any, out any) error {
	out.(*client.Changes).ExecutionID = "another-execution"
	return nil
}
func TestChangeNavigationRequiresExactExecution(t *testing.T) {
	if _, err := loadTurnChanges(t.Context(), wrongChangePage{}, "one", "requested", false); err == nil {
		t.Fatal("displayed a different execution")
	}
	contextLine := client.DiffLine{Kind: "context", OldLine: 4, NewLine: 3}
	removed := client.DiffLine{Kind: "removed", OldLine: 8}
	added := client.DiffLine{Kind: "added", NewLine: 7}
	for _, tc := range []struct {
		rows []client.DiffLine
		want int
	}{
		{[]client.DiffLine{contextLine, added}, 7}, {[]client.DiffLine{contextLine, removed, added}, 7},
		{[]client.DiffLine{contextLine, removed}, 3}, {[]client.DiffLine{removed}, 0},
	} {
		if got := changeLine(tc.rows); got != tc.want {
			t.Fatal(got, tc.want)
		}
	}
}

func TestTraceChangesAndEditorReturn(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(r http.ResponseWriter, req *http.Request) {
		n := int(calls.Add(1))
		if n == 1 {
			toolReply(r, n, "edit_file", client.Params{"path": "note.md", "edits": []client.Params{{"old_text": "original", "new_text": "changed"}}})
			return
		}
		messageReply(r, n, "ok")
	}))
	t.Cleanup(server.Close)
	svc := testservice.Start(t, server.URL)
	path := filepath.Join(svc.Workspace, "note.md")
	if err := os.WriteFile(path, []byte("a\nb\noriginal\nd\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.input.Set("change the note")
	w.send()
	waitUI(t, w, tt, func() bool { return w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" })
	execID := w.view.Peek().LastResult.ExecutionID
	w.showTrace("")
	tt.Advance(300 * time.Millisecond)
	if err := tt.Click("Task changes"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.changes.Peek() != nil && !w.diffBusy.Peek() })
	if w.changes.Peek().ExecutionID != execID {
		t.Fatal("wrong diff")
	}
	if err := tt.Click("Open file"); err != nil {
		t.Fatal(err)
	}
	w.refreshFiles()
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	if line := w.tree.preview.Peek().CursorPos().Line; line != 2 {
		t.Fatalf("wrong line %d", line)
	}
	if err := tt.Click("Back to task changes"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.changes.Peek() != nil && !w.diffBusy.Peek() })
	if w.panel.Peek() != "changes" || w.changeExecution != execID || w.changes.Peek().Files[w.file.Peek()].Path != "note.md" || calls.Load() != 2 {
		t.Fatal("lost execution or file on return")
	}
}
