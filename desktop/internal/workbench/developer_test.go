package workbench

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func TestDocumentSaveAndConflict(t *testing.T) {
	other := t.TempDir()
	svc := testservice.Start(t, "http://127.0.0.1:1")
	file := filepath.Join(svc.Workspace, "source.go")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("\ufeffpackage sample\r\n")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	w.previewFile("source.go")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	d := w.tree.document("source.go")
	if d == nil || d.state.ReadOnly {
		t.Fatal("editor unavailable")
	}
	d.state.Buffer.Edit(editor.Edit{Start: 8, End: 14, Text: "updated"})
	tt.Frame()
	if !d.dirty.Peek() {
		t.Fatal("missing dirty flag")
	}
	tt.Key(ui.Cmd, ui.KeyS)
	waitUI(t, w, tt, func() bool { return !d.dirty.Peek() })
	if body, _ := os.ReadFile(file); string(body) != "\ufeffpackage updated\r\n" {
		t.Fatal(string(body))
	}
	d.state.Buffer.Edit(editor.Edit{Start: 8, End: 15, Text: "draft"})
	w.open(other)
	waitUI(t, w, tt, w.canSubmit)
	if !hasModified(w.allDocuments()) || w.tree.document("source.go") != nil {
		t.Fatal("dirty state not scoped")
	}
	write("package external\n")
	w.open(svc.Workspace)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && d.changed.Peek() })
	w.saveDocuments([]*document{d}, nil)
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != nil })
	if w.dialog.Peek().title != "Compare with disk" || !d.dirty.Peek() || !strings.Contains(d.state.Buffer.String(), "draft") {
		t.Fatal("lost draft on conflict")
	}
	if body, _ := os.ReadFile(file); string(body) != "package external\n" {
		t.Fatal("overwrote external change")
	}
	w.dismiss()
	w.closeDocs([]*document{d})
	tt.Advance(time.Second)
	if err := tt.Click("Cancel"); err != nil {
		t.Fatal(err)
	}
	if w.tree.document("source.go") == nil {
		t.Fatal("cancel dropped edits")
	}
	w.closeDocs([]*document{d})
	tt.Advance(time.Second)
	if err := tt.Click("Discard"); err != nil {
		t.Fatal(err)
	}
	if w.tree.document("source.go") != nil {
		t.Fatal("discard did not close tab")
	}
}

func TestWorkspaceTextSearchAndGitPanel(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	svc := testservice.Start(t, "http://127.0.0.1:1")
	if err := exec.Command("git", "init", "-q", svc.Workspace).Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svc.Workspace, "文件.txt"), []byte("first\nhello preview\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	tt.Key(ui.Cmd|ui.Shift, ui.KeyF)
	tt.Advance(350 * time.Millisecond)
	tt.Type("hello preview")
	waitUI(t, w, tt, func() bool { _, ok := tt.Find("文件.txt:2"); return ok })
	tt.Key(0, ui.KeyEnter)
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	if w.tree.preview.Peek().CursorPos().Line != 1 {
		t.Fatal("did not navigate to matching line")
	}
	tt.Key(ui.Cmd|ui.Shift, ui.KeyG)
	waitUI(t, w, tt, func() bool { return w.panel.Peek() == "git" && w.git.repo.Peek() != nil })
	for _, f := range w.git.repo.Peek().Changes {
		if f.Path == "文件.txt" {
			w.gitChange(f)
			break
		}
	}
	waitUI(t, w, tt, func() bool { return w.git.preview.Peek().Untracked != "" })
	if err := tt.Click("Stage"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.git.preview.Peek().Change.Staged })
	w.git.message.Set("fixture change")
	tt.Frame()
	if err := tt.Click("Commit…"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if err := tt.Click("Commit"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.git.repo.Peek().Head != "(initial)" })
	w.gitHistory()
	w.refreshGit(false) // periodic refresh must not supersede the requested history
	waitUI(t, w, tt, func() bool {
		return w.git.commit.Peek() != "" && strings.Contains(w.git.preview.Peek().Patch, "hello preview")
	})
}

func TestTerminalSplitDoesNotRestart(t *testing.T) {
	if os.Getenv("MYGO_GHOSTTY_VT") == "" {
		t.Skip("terminal library required")
	}
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("terminal")
	tt.Frame()
	first := w.activeShell.Peek()
	w.splitTerminal(true)
	tt.Frame()
	p := w.splitShell.Peek()
	if p.first != first || p.second == nil || p.second == first {
		t.Fatal("expected two shells")
	}
	w.splitTerminal(false)
	tt.Frame()
	next := w.splitShell.Peek()
	if next.first != first || next.second != p.second || next.across {
		t.Fatal("split replaced terminal")
	}
	p.second.name.Set("renamed")
	w.selectShell(p.second)
	tt.Frame()
	w.removeShell(first)
	tt.Frame()
	if w.activeShell.Peek() != p.second || w.splitShell.Peek().first != nil || p.second.exited.Peek() {
		t.Fatal("closing pane killed wrong shell")
	}
}

func TestSaveUsesEditedSnapshotAndPreservesLaterInput(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	name := "draft.txt"
	file := filepath.Join(svc.Workspace, name)
	if err := os.WriteFile(file, []byte("A"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	w.previewFile(name)
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	d := w.tree.document(name)
	d.state.Buffer.Edit(editor.Edit{Start: 1, End: 1, Text: "B"})
	w.saveDocuments([]*document{d}, nil)
	d.state.Buffer.Edit(editor.Edit{Start: 2, End: 2, Text: "C"})
	waitUI(t, w, tt, func() bool { return !d.busy.Peek() })
	if b, _ := os.ReadFile(file); string(b) != "AB" || !d.dirty.Peek() || d.state.Buffer.String() != "ABC" {
		t.Fatal("save acknowledged later input")
	}
	w.beforeCloseDocs(w.allDocuments(), func() { t.Fatal("closed after cancel") })
	tt.Advance(time.Second)
	if err := tt.Click("Cancel"); err != nil {
		t.Fatal(err)
	}
}

func TestMarkdownPreviewUsesTheOpenBuffer(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	dir := filepath.Join(svc.Workspace, "docs")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"a.md": "# On disk\n\n[Next](b%20file.md)\n", "b file.md": "# Next file", "bad.md": "a\x00b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	w.previewFile("docs/a.md")
	waitUI(t, w, tt, func() bool { return slices.Contains(tt.Texts(), "On disk") })
	d := w.tree.document("docs/a.md")
	if d == nil || !d.rendered.Peek() {
		t.Fatal("no rendered view")
	}
	if err := tt.Click("Show source"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	d.state.Buffer.Edit(editor.Edit{Start: 2, End: 9, Text: "Local draft"})
	if err := tt.Click("Preview"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !d.dirty.Peek() || !slices.Contains(tt.Texts(), "Local draft") {
		t.Fatal("preview ignored local edits")
	}
	if !w.documentLink(d.name, "b%20file.md") {
		t.Fatal("unhandled relative link")
	}
	waitUI(t, w, tt, func() bool { return w.tree.document("docs/b file.md") != nil })
	if !w.documentLink(d.name, "../../outside") || w.tree.file.Peek() != "docs/b file.md" {
		t.Fatal("left workspace")
	}
	w.previewFile("docs/bad.md")
	waitUI(t, w, tt, func() bool { return w.tree.problem.Peek() != "" })
	// Before the slow read can post its result, switch to the existing tab.
	w.previewFile("docs/bad.md")
	w.openDocument(d.name, 1)
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() == d.state })
	if d.rendered.Peek() || !d.dirty.Peek() || w.tree.problem.Peek() != "" {
		t.Fatal("lost source edit or retained stale error")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "a.md")); err != nil || !strings.HasPrefix(string(raw), "# On disk") {
		t.Fatal("preview saved unsent changes", err)
	}
}
