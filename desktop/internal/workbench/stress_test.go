package workbench

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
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
		sample := func(n int) int {
			runtime.GC()
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			g := runtime.NumGoroutine()
			t.Logf("switches=%d live_heap_mib=%.2f goroutines=%d", n, float64(m.HeapAlloc)/(1<<20), g)
			return g
		}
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
				baseline = sample(n)
			} else if n%1000 == 0 {
				sample(n)
			}
		}
		time.Sleep(300 * time.Millisecond)
		after := sample(n)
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
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=Fixture", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Dir = svc.Workspace
		if err := cmd.Run(); err != nil {
			t.Fatal(args[0], err)
		}
	}
	git("init", "-q", "-b", "main")
	git("add", "dir199/499.txt")
	git("commit", "-qm", "base")
	git("switch", "-qc", "other")
	if err := os.WriteFile(filepath.Join(svc.Workspace, "dir199", "499.txt"), []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "edit")
	git("switch", "-q", "main")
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
	waitUI(t, w, tt, func() bool {
		return w.tree.document("dir199/499.txt") != nil && w.git.repo.Peek() != nil && !w.git.loading
	})
	if count := len(w.git.repo.Peek().Changes); count != 99999 {
		t.Fatal("unexpected git change count", count)
	}
	start = time.Now()
	git("switch", "-q", "other")
	waitUI(t, w, tt, func() bool {
		return w.git.repo.Peek() != nil && w.git.repo.Peek().Branch == "other" && w.tree.preview.Peek() != nil && w.tree.preview.Peek().Buffer.String() == "updated"
	})
	t.Logf("100k branch switch to visible refresh=%s", time.Since(start))
}

func BenchmarkQuickOpen(b *testing.B) {
	paths := make([]string, 12000)
	for i := range paths {
		paths[i] = fmt.Sprintf("pkg/%03d/handler_%04d.go", i%100, i)
	}
	for _, q := range []string{"", "handler", "hgo", "not-found"} {
		b.Run("query="+q, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				matchPaths(paths, q)
			}
		})
	}
}

func BenchmarkComposerFrame(b *testing.B) {
	for _, files := range []int{0, 5} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			w := New(platform.Bundle{}, "test", "")
			defer w.Close()
			w.dir.Set(b.TempDir())
			w.draftKey = "bench"
			for i := range files {
				w.files.Set(append(w.files.Peek(), attachment{
					Name: fmt.Sprintf("文件-%d.txt", i), MediaType: "text/plain",
					Data: []byte(strings.Repeat("中文ab", 16<<10)),
				}))
			}
			tt := ui.NewTester(w.View, 1140, 760)
			defer tt.Close()
			tt.Frame()
			if err := tt.Focus("Message"); err != nil {
				b.Fatal(err)
			}
			tt.Type("输入")
			b.ReportAllocs()
			for b.Loop() {
				tt.Type("字")
				tt.Key(0, ui.KeyBackspace)
			}
			if w.input.Peek() != "输入" {
				b.Fatal("draft did not survive editing")
			}
		})
	}
}

func TestDesktopInteractionLatency(t *testing.T) {
	if os.Getenv("LUNE_DESKTOP_STRESS") != "1" {
		t.Skip("opt-in interaction benchmark")
	}
	w := New(platform.Bundle{}, "test", "")
	defer w.Close()
	w.dir.Set(t.TempDir())
	w.draftKey = "bench"
	rows := make([]*message, 10000)
	for i := range rows {
		id := fmt.Sprintf("message-%05d", i)
		rows[i] = &message{key: id, role: "assistant", offset: i, text: ui.NewSignal(id), done: ui.NewSignal(true)}
	}
	w.rows.Set(rows)
	tt := ui.NewTester(w.View, 1140, 760)
	defer tt.Close()
	tt.Frame()
	if err := tt.Focus("Message"); err != nil {
		t.Fatal(err)
	}
	var typing, jumps, captures []time.Duration
	checkImage := func() {
		t.Helper()
		start := time.Now()
		if tt.Image() == nil {
			t.Fatal("missing rendered frame")
		}
		captures = append(captures, time.Since(start))
	}
	for i := range 24 {
		start := time.Now()
		tt.Type("字")
		tt.Frame()
		typing = append(typing, time.Since(start))
		if len([]rune(w.input.Peek())) != i+1 {
			t.Fatal("lost input")
		}
		checkImage()
		key := rows[(i*7919)%len(rows)].key
		start = time.Now()
		w.showChat(key)
		visible := false
		for frames := 0; frames < 15; frames++ {
			tt.Advance(17 * time.Millisecond)
			tt.Frame()
			if el := w.reading.mounted[key]; el.Valid() && el.Bounds().Y >= w.reading.list.Bounds().Y-1 && el.Bounds().Y < w.reading.list.Bounds().Y+w.reading.list.Bounds().H {
				visible = true
				break
			}
		}
		jumps = append(jumps, time.Since(start))
		if !visible || !slices.Contains(tt.Texts(), key) {
			t.Fatal("turn not rendered", key)
		}
		checkImage()
	}
	for label, samples := range map[string][]time.Duration{"input": typing, "jump": jumps, "capture": captures} {
		slices.Sort(samples)
		t.Logf("tester 10k %s frame median=%s p95=%s", label, samples[len(samples)/2], samples[(95*len(samples)-1)/100])
	}
}
