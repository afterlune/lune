package workbench

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

func TestDesktopStress(t *testing.T) {
	if os.Getenv("LUNE_DESKTOP_STRESS") != "1" {
		t.Skip("opt-in temporary workspace stress test")
	}
	if os.Getenv("MYGO_GHOSTTY_VT") == "" || os.Getenv("LUNE_TEST_BIN") == "" {
		t.Fatal("set bundled terminal and test helper paths")
	}
	// The embedded host owns opened workspaces until shutdown.
	spaces := t.TempDir()
	svc := testservice.Start(t, "http://127.0.0.1:1")
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	t.Run("Sessions", func(t *testing.T) {
		var sessions [10]client.Session
		for i := range sessions {
			if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": false}, &sessions[i]); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		var baseline int
		until := start
		if arg := os.Getenv("LUNE_DESKTOP_SOAK"); arg != "" {
			d, err := time.ParseDuration(arg)
			if err != nil || d <= 0 {
				t.Fatal("invalid soak duration")
			}
			until = start.Add(d)
		}
		n := 0
		for n < 500 || time.Now().Before(until) {
			id := sessions[n%len(sessions)].ID
			w.selectSession(id)
			waitUI(t, w, tt, func() bool { return w.ready.Peek() && w.view.Peek() != nil && w.view.Peek().Session.ID == id })
			n++
			if n == 50 {
				baseline = runtime.NumGoroutine()
			}
		}
		time.Sleep(300 * time.Millisecond)
		after := runtime.NumGoroutine()
		t.Logf("session switches=%d duration=%s goroutines=%d -> %d", n, time.Since(start), baseline, after)
		if after > baseline+12 {
			t.Fatal("session workers retained")
		}
	})
	t.Run("Spaces", func(t *testing.T) {
		w.input.Set("private draft")
		for i := 1; i < 20; i++ {
			dir := filepath.Join(spaces, fmt.Sprint(i))
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			w.open(dir)
			waitUI(t, w, tt, w.canSubmit)
			if w.input.Peek() != "" {
				t.Fatal("workspace leaked draft")
			}
		}
		w.open(svc.Workspace)
		waitUI(t, w, tt, w.canSubmit)
		if w.input.Peek() != "private draft" || len(w.studio.spaces) < 20 {
			t.Fatal("workspace restoration", len(w.studio.spaces))
		}
	})
	t.Run("Terminals", func(t *testing.T) {
		w.openPanel("terminal")
		for range 7 {
			w.newShell(nil)
		}
		tabs := w.shells.Peek()
		if len(tabs) != 8 {
			t.Fatal("failed to start eight terminals")
		}
		tt.Frame()
		for _, tab := range tabs {
			w.removeShell(tab)
		}
		for _, tab := range tabs {
			select {
			case <-tab.term.Done():
			case <-time.After(6 * time.Second):
				t.Fatal("terminal retained")
			}
		}
	})
}
func TestDesktopLargeWorkspace(t *testing.T) {
	if os.Getenv("LUNE_DESKTOP_STRESS") != "1" {
		t.Skip("creates 100,000 temporary files")
	}
	svc := testservice.Start(t, "http://127.0.0.1:1")
	for i := range 200 {
		dir := filepath.Join(svc.Workspace, fmt.Sprintf("dir%03d", i))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for j := range 500 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%03d.txt", j)), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	w, tt := testerWindow(t, svc)
	waitUI(t, w, tt, w.canSubmit)
	start := time.Now()
	w.openPanel("files")
	waitUI(t, w, tt, func() bool { return len(w.tree.entries.Peek()) > 0 })
	t.Logf("100k files first page=%s", time.Since(start))
	start = time.Now()
	idx, err := collectPaths(t.Context(), w.peer, 12000, 30)
	if err != nil || len(idx.paths) != 12000 {
		t.Fatal("unexpected quick-open budget", err)
	}
	t.Logf("bounded quick-open index=%s", time.Since(start))
	w.previewFile("dir199/499.txt")
	waitUI(t, w, tt, func() bool { return w.tree.document("dir199/499.txt") != nil })
}
