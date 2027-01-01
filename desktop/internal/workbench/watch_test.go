package workbench

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
