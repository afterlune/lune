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
)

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
	w.refreshVisible(true)
	has := func(name string) bool {
		return slices.ContainsFunc(w.tree.entries.Peek(), func(r treeRow) bool { return r.path == name })
	}
	if has("new-000") {
		t.Fatal("ran a hidden redraw")
	}
	w.workspaceShown()
	w.refreshVisible(true)
	waitUI(t, w, tt, func() bool { return has("new-031") && has("note-244") })
}

func TestWorkspaceWatcherStopsAndBatches(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := make(chan bool, 10)
	updates := make(chan []string)
	done := make(chan struct{})
	go func() { defer close(done); watchWorkspace(ctx, dir, updates, func(list bool) { events <- list }) }()
	updates <- []string{"."}
	updates <- []string{"."}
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
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher leaked")
	}
}
