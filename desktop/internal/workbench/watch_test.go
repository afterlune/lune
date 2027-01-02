package workbench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui/editor"
)

func TestClosingEditorRechecksAndRebindsPreviousDirectory(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	for _, dir := range []string{"one", "two"} {
		if err := os.Mkdir(filepath.Join(svc.Workspace, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(svc.Workspace, dir, "note"), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	for _, file := range []string{"one/note", "two/note"} {
		w.previewFile(file)
		waitUI(t, w, tt, func() bool { return w.tree.document(file) != nil })
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(svc.Workspace, "one", "note"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("external")
	// Capture the actual subscription request without depending on OS scheduling.
	w.watchDirs = make(chan []string, 1)
	checkDirs := func(want ...string) {
		t.Helper()
		select {
		case dirs := <-w.watchDirs:
			if !slices.Equal(dirs, want) {
				t.Fatalf("watching %v, want %v", dirs, want)
			}
		default:
			t.Fatal("editor change did not update watches")
		}
	}
	w.closeDocs([]*document{w.tree.document("two/note")})
	checkDirs(".", ".git", "one")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek().Buffer.String() == "external" })
	w.toggle("files")
	write("reopened")
	w.refreshVisible(false)
	if w.tree.preview.Peek().Buffer.String() != "external" {
		t.Fatal("hidden editor was refreshed")
	}
	w.openPanel("files")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek().Buffer.String() == "reopened" })
	d := w.tree.document("one/note")
	d.state.Buffer.Edit(editor.Edit{Start: 0, End: 8, Text: "draft"})
	w.checkDocument()
	write("newer")
	w.refreshVisible(false)
	waitUI(t, w, tt, func() bool { return d.changed.Peek() })
	if d.state.Buffer.String() != "draft" {
		t.Fatal("external change overwrote unsaved edits")
	}
	w.closeDocs([]*document{d})
	tt.Advance(time.Second)
	if err := tt.Click("Discard"); err != nil {
		t.Fatal(err)
	}
	checkDirs(".", ".git")
}

func TestRefreshPreservesLoadedPagesAndRecoversHiddenChanges(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	write := func(prefix string, n int) {
		t.Helper()
		for i := range n {
			if err := os.WriteFile(filepath.Join(svc.Workspace, fmt.Sprintf("%s-%03d", prefix, i)), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("note", 245)
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	w.openPanel("files")
	waitUI(t, w, tt, func() bool { return w.tree.dirs[""] != nil })
	if !w.tree.dirs[""].More {
		t.Fatal("expected a second page")
	}
	w.folder("", w.tree.dirs[""].NextOffset)
	waitUI(t, w, tt, func() bool { return w.tree.dirs[""] != nil && !w.tree.dirs[""].More })
	w.desktop.hidden.Set(true)
	write("new", 32)
	for i := range 32 {
		from := filepath.Join(svc.Workspace, fmt.Sprintf("note-%03d", i))
		to := filepath.Join(svc.Workspace, fmt.Sprintf("renamed-%03d", i))
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	w.refreshVisible(true)
	has := func(name string) bool {
		return slices.ContainsFunc(w.tree.entries.Peek(), func(r treeRow) bool { return r.path == name })
	}
	if has("new-000") {
		t.Fatal("ran a hidden redraw")
	}
	w.workspaceShown()
	w.refreshVisible(true)
	waitUI(t, w, tt, func() bool { return has("new-031") && has("note-244") && has("renamed-031") })
	if has("note-000") {
		t.Fatal("stale directory entry survived hidden batch rename")
	}
}

func TestWorkspaceWatcherStopsAndBatches(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan bool, 10)
	updates := make(chan []string)
	done := make(chan struct{})
	go func() { defer close(done); watchWorkspace(ctx, dir, updates, func(list bool) { events <- list }) }()
	updates <- []string{".", ".git"}
	updates <- []string{".", ".git"}
	for i := range 6 {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte{byte(i)}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case list := <-events:
		if !list {
			t.Error("new file undetected")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missed event")
	}
	select {
	case <-events:
		t.Error("unbatched writes")
	case <-time.After(350 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/topic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case list := <-events:
		if !list {
			t.Fatal("branch switch did not invalidate the file index")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("missed branch switch")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher leaked")
	}
}
