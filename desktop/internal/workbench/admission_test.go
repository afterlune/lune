package workbench

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/terminal"
	"github.com/afterlune/lune/desktop/internal/testservice"
)

// Use the packaged PTY, not the desktop's own client, to observe the OS lease.
// A separate CLI binary is supplied by the native package test.
func observeOccupiedTurn(t *testing.T, svc testservice.Service, id string) {
	t.Helper()
	if os.Getenv("LUNE_TEST_CLI") == "" {
		return
	}
	t.Setenv("LUNE_TEST_SESSION", id)
	shell, command := "/bin/sh", "exec \"$LUNE_TEST_CLI\" --tui --session \"$LUNE_TEST_SESSION\"\r"
	if runtime.GOOS == "windows" {
		shell, command = os.Getenv("COMSPEC"), "\"%LUNE_TEST_CLI%\" --tui --session \"%LUNE_TEST_SESSION%\"\r"
	}
	tty, err := terminal.OpenShell(svc.PTY, svc.Workspace, shell)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	if err = tty.Resize(128, 40); err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(tty, command); err != nil {
		t.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		var output bytes.Buffer
		buf := make([]byte, 4096)
		for output.Len() < 1<<20 {
			n, err := tty.Read(buf)
			output.Write(buf[:n])
			if bytes.Contains(output.Bytes(), []byte("Session in use")) && bytes.Contains(output.Bytes(), []byte("committed-marker")) {
				ready <- true
				return
			}
			if err != nil {
				break
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("TUI did not show read-only committed history")
		}
		_, _ = io.WriteString(tty, "\x03")
	case <-time.After(9 * time.Second):
		t.Fatal("TUI did not observe desktop session lease")
	}
}

// Stop pumping UI callbacks while the host crosses each persistence boundary.
// The window never applies the original response. Its next link must settle
// the exact identity from the journal, not reconstruct a second submission.
func TestDesktopAdmissionAcrossDisconnect(t *testing.T) {
	for _, point := range []string{"before-admission", "before-reply", "after-tool"} {
		t.Run(point, func(t *testing.T) {
			other := t.TempDir()
			entered, advanced := make(chan struct{}), make(chan struct{})
			start, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(start) })
			complete := sync.OnceFunc(func() { close(finish) })
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == "/models" {
					rw.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(rw, `{"data":[{"id":"fixture"}]}`)
					return
				}
				if req.Method != http.MethodPost || req.URL.Path != "/responses" {
					t.Error("unexpected request", req.Method, req.URL.Path)
					http.NotFound(rw, req)
					return
				}
				switch n := int(calls.Add(1)); n {
				case 1:
					close(entered)
					select {
					case <-start:
					case <-req.Context().Done():
						return
					}
					toolReply(rw, n, "edit_file", client.Params{"path": "handoff.txt", "edits": []client.Params{{"old_text": "seed", "new_text": "seed\nhandoff-marker"}}})
				case 2:
					close(advanced)
					select {
					case <-finish:
					case <-req.Context().Done():
						return
					}
					messageReply(rw, n, "handoff-complete")
				default:
					t.Error("unexpected model call")
					messageReply(rw, n, "unexpected")
				}
			}))
			defer provider.Close()
			defer complete()
			defer release()
			svc := testservice.Start(t, provider.URL)
			if err := os.WriteFile(filepath.Join(svc.Workspace, "handoff.txt"), []byte("seed"), 0600); err != nil {
				t.Fatal(err)
			}
			w, tt := testerWindow(t, svc)
			waitUI(t, w, tt, w.canSubmit)
			var s client.Session
			if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": true, "history": []client.Params{{"type": "message", "role": "user", "content": "committed-marker"}}}, &s); err != nil {
				t.Fatal(err)
			}
			if err := w.peer.Call(t.Context(), "session.setTitle", client.Params{"sessionId": s.ID, "title": "Marker verification"}, nil); err != nil {
				t.Fatal(err)
			}
			w.selectSession(s.ID)
			waitUI(t, w, tt, func() bool { return w.canSubmit() && w.view.Peek() != nil })
			original := w.peer
			j := w.journal
			if point == "before-admission" {
				original.Close()
			}
			const input = "append a marker"
			w.input.Set(input)
			w.send()
			bound, stop := context.WithTimeout(t.Context(), 8*time.Second)
			defer stop()
			var ref client.Reference
			for {
				pending, err := j.Pending()
				if err != nil || len(pending) > 1 {
					t.Fatal("unexpected pending receipts", len(pending), err)
				}
				if len(pending) == 1 {
					ref = pending[0]
					break
				}
				select {
				case <-bound.Done():
					t.Fatal("no submission identity")
				case <-time.After(time.Millisecond):
				}
			}
			wait := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(8 * time.Second):
					t.Fatal("missed controlled turn boundary")
				}
			}
			if point != "before-admission" {
				wait(entered)
			}
			if point == "after-tool" {
				release()
				wait(advanced)
			}
			w.open(other)
			waitUI(t, w, tt, w.canSubmit)
			if w.input.Peek() != "" || len(w.receipts.Peek()) > 0 {
				t.Fatal("receipt or draft visible in another workspace")
			}
			if point != "before-admission" {
				observeOccupiedTurn(t, svc, s.ID)
			}
			w.open(svc.Workspace)
			waitUI(t, w, tt, func() bool {
				return w.ready.Peek() && !w.checking.Peek() && w.selected.Peek() == s.ID && len(w.receipts.Peek()) == 1
			})
			rec := w.receipts.Peek()[0]
			if rec.Reference != ref {
				t.Fatal("different submission after reconnect")
			}
			if point == "before-admission" {
				if rec.Status != "unknown" || calls.Load() != 0 || w.input.Peek() != input || w.canSubmit() {
					t.Fatal("lost draft or replayed without confirmation", rec.Status)
				}
				if id, status, err := local.TaskReceipt(t.Context(), svc.Workspace, s.ID, ref.ID); err != nil || id != "" || status != "" {
					t.Fatal("unexpected durable turn", err)
				}
				tt.Advance(400 * time.Millisecond)
				if err := tt.Click("Retry"); err != nil {
					t.Fatal(err)
				}
				waitUI(t, w, tt, func() bool { return !w.sending.Peek() && len(w.receipts.Peek()) == 0 })
				wait(entered)
				observeOccupiedTurn(t, svc, s.ID)
			} else if rec.Status != "accepted" || rec.ExecutionID == "" {
				t.Fatal("missing acceptance", rec.Status)
			}
			release()
			wait(advanced)
			complete()
			waitUI(t, w, tt, func() bool { return w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" })
			v := w.view.Peek()
			id, status, err := local.TaskReceipt(t.Context(), svc.Workspace, s.ID, ref.ID)
			if err != nil || status != "completed" || id != v.LastResult.ExecutionID || rec.ExecutionID != "" && rec.ExecutionID != id {
				t.Fatal("receipt and history disagree", err, status)
			}
			if w.input.Peek() != "" || len(v.State.Queue) != 0 || calls.Load() != 2 || !strings.Contains(exportText(v), "handoff-complete") {
				t.Fatal("unexpected draft, queue, history or attempt count", calls.Load())
			}
			data, err := os.ReadFile(filepath.Join(svc.Workspace, "handoff.txt"))
			if err != nil || string(data) != "seed\nhandoff-marker" {
				t.Fatal("expected a single durable write", err)
			}
			if _, err = os.Stat(filepath.Join(other, "handoff.txt")); !os.IsNotExist(err) {
				t.Fatal("side effect crossed workspaces")
			}
		})
	}
}
