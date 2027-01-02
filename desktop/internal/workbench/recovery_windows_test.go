package workbench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/automation"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/testservice"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func TestRestartRecoveryDoesNotSubmitOrOverwrite(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	dir := t.TempDir()
	file := filepath.Join(svc.Workspace, "saved.txt")
	if err := os.WriteFile(file, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	open := func() (*Window, *ui.Tester) {
		vault, err := platform.OpenPrivate(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
		w.usePrivate(vault)
		w.StartupDial = client.StartLocal(svc.Core, svc.Workspace)
		tt := ui.NewTester(w.View, 1320, 860)
		waitUI(t, w, tt, w.canSubmit)
		return w, tt
	}
	w, tt := open()
	// A draft must win over the first session returned during startup.
	var newer client.Session
	if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": true}, &newer); err != nil {
		t.Fatal(err)
	}
	w.input.Set("unfinished 中文")
	w.task.plan.Set(true)
	w.addReference(reference{Title: "demo", Text: "fragment"})
	w.openPanel("files")
	w.previewFile("saved.txt")
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	w.tree.preview.Peek().Buffer.Edit(editor.Edit{Text: "edit "})
	w.flushRecovery()
	w.Close()
	tt.Close()
	if err := os.WriteFile(file, []byte("new external content"), 0600); err != nil {
		t.Fatal(err)
	}
	w, tt = open()
	defer tt.Close()
	defer w.Close()
	waitUI(t, w, tt, func() bool { return w.tree.preview.Peek() != nil })
	if len(w.sessions.Peek()) != 1 || w.sessions.Peek()[0].ID != newer.ID {
		t.Fatal("missing session list after restoring a new draft")
	}
	if w.input.Peek() != "unfinished 中文" || !w.task.plan.Peek() || len(w.refs.Peek()) != 1 || w.selected.Peek() != "" {
		t.Fatal("lost draft")
	}
	if d := w.tree.document("saved.txt"); d == nil || !d.dirty.Peek() || !d.changed.Peek() || d.state.Buffer.String() != "edit disk" {
		t.Fatal("lost buffer or conflict")
	}
	if data, _ := os.ReadFile(file); string(data) != "new external content" {
		t.Fatal("restoration wrote disk")
	}
	tt.Advance(time.Second)
	tasks, err := svc.Core.Tasks(context.Background())
	if err != nil || len(tasks) > 0 {
		t.Fatal("restored work ran", err)
	}
}

func TestCreateScheduleFromDialog(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	db, err := platform.OpenPrivate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
	w.usePrivate(db)
	tt := ui.NewTester(w.View, 1320, 820)
	defer tt.Close()
	defer w.Close()
	waitUI(t, w, tt, func() bool { return w.canSubmit() && len(w.selection.models.Peek()) > 0 })
	w.automations()
	tt.Advance(400 * time.Millisecond)
	if err := tt.Click("New schedule"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(400 * time.Millisecond)
	for field, value := range map[string]string{"Schedule name": "任务名称", "Task prompt": "check this project"} {
		if err := tt.Focus(field); err != nil {
			t.Fatal(err)
		}
		tt.Type(value)
	}
	tt.Frame()
	if err := tt.Click("Save & enable"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	c, _, err := (automation.Store{Private: db}).Load()
	if err != nil || len(c.Rules) != 1 || c.Rules[0].Name != "任务名称" || c.Rules[0].Permission != "read-only" {
		t.Fatal("did not create a read-only schedule", err, w.task.errorText.Peek())
	}
}

func TestRecoveryConcurrentCopies(t *testing.T) {
	dir := t.TempDir()
	open := func() *Window {
		db, err := platform.OpenPrivate(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := New(platform.Bundle{}, "test", "")
		w.usePrivate(db)
		w.scope = "local\x00workspace"
		w.restoreDraft()
		t.Cleanup(w.Close)
		return w
	}
	a, b := open(), open()
	for i, w := range []*Window{a, b} {
		w.input.Set([]string{"first", "second"}[i])
		if !w.flushRecovery() {
			t.Fatal("flush")
		}
	}
	items, err := recoveryItems(a.private, a.scope)
	if err != nil || len(items) != 2 || items[0].At.IsZero() || items[0].Draft.Text != "second" || items[1].Draft.Text != "first" {
		t.Fatal("lost competing draft", err)
	}
	if _, err = a.private.Put(items[0].bucket, items[0].ID, items[0].revision, nil); err != nil {
		t.Fatal(err)
	}
	b.input.Set("third")
	if !b.flushRecovery() {
		t.Fatal("edit after removal")
	}
	items, err = recoveryItems(a.private, a.scope)
	if err != nil || len(items) != 2 || items[0].Draft.Text != "third" || items[1].Draft.Text != "first" {
		t.Fatal("recreated conflict", err)
	}
	b.input.Set("")
	if !b.flushRecovery() {
		t.Fatal("clear conflict")
	}
	items, err = recoveryItems(a.private, a.scope)
	if err != nil || len(items) != 1 || items[0].Draft.Text != "first" {
		t.Fatal("removed other window", err)
	}
	items, err = recoveryItems(a.private, "other")
	if err != nil || len(items) != 0 {
		t.Fatal("workspace isolation")
	}
}
func TestRecoveryIndependentFileWrites(t *testing.T) {
	svc := testservice.Start(t, "http://127.0.0.1:1")
	db, err := platform.OpenPrivate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
	w.usePrivate(db)
	tt := ui.NewTester(w.View, 1240, 760)
	defer tt.Close()
	defer w.Close()
	waitUI(t, w, tt, w.canSubmit)
	first := w.restoreBuffer(unsavedFile{Name: "a.txt", Text: "unsaved"})
	w.restoreBuffer(unsavedFile{Name: "b.txt", Text: "unchanged"})
	if !w.flushRecovery() {
		t.Fatal("edits")
	}
	before, err := recoveryItems(db, w.scope)
	if err != nil || len(before) != 2 {
		t.Fatal("files", err)
	}
	first.state.Buffer.Edit(editor.Edit{Text: "new "})
	w.input.Set("pending")
	tt.Advance(500 * time.Millisecond)
	w.writer.done.Wait()
	after, err := recoveryItems(db, w.scope)
	if err != nil || len(after) != 3 || after[1].revision == before[0].revision || after[2].revision != before[1].revision {
		t.Fatal("unchanged editor rewritten or draft missing", err, len(after))
	}
	w.recoveryCenter()
	pending := w.dialog.Peek()
	waitUI(t, w, tt, func() bool { return w.dialog.Peek() != pending })
	w.reviewRecovery(after[0])
	tt.Advance(400 * time.Millisecond)
	if err := tt.Click("Restore in new session"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.selected.Peek() != "" && w.input.Peek() == "pending" })
	if tasks, err := svc.Core.Tasks(t.Context()); err != nil || len(tasks) > 0 {
		t.Fatal("implicit submission", err)
	}
}

// The journal and the encrypted draft have different storage. An accepted
// response must still be discoverable if clearing its draft fails.
func TestSubmissionDraftBarriers(t *testing.T) {
	for _, failure := range []string{"before-send", "after-admission", "later-edit"} {
		t.Run(failure, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
				messageReply(rw, int(calls.Add(1)), "saved")
			}))
			defer provider.Close()
			svc := testservice.Start(t, provider.URL)
			dir := t.TempDir()
			db, err := platform.OpenPrivate(dir)
			if err != nil {
				t.Fatal(err)
			}
			w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
			w.usePrivate(db)
			tt := ui.NewTester(w.View, 1200, 830)
			defer tt.Close()
			defer w.Close()
			waitUI(t, w, tt, w.canSubmit)
			var session client.Session
			if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": true}, &session); err != nil {
				t.Fatal(err)
			}
			w.selectSession(session.ID)
			waitUI(t, w, tt, func() bool { return w.canSubmit() && w.view.Peek() != nil })
			w.input.Set("draft for admission")
			if !w.flushRecovery() {
				t.Fatal("initial backup")
			}
			if failure == "before-send" {
				db.Close()
				w.send()
				waitUI(t, w, tt, func() bool { return !w.sending.Peek() })
				rows, err := svc.Core.Tasks(t.Context())
				if err != nil || len(rows) != 0 || calls.Load() != 0 || w.input.Peek() != "draft for admission" || w.flushRecovery() {
					t.Fatal("failed backup allowed admission or lost input", err)
				}
				return
			}
			w.send()
			// Hold delivery of the RPC response until the provider is called.
			for end := time.Now().Add(5 * time.Second); calls.Load() == 0 && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
			if calls.Load() != 1 {
				t.Fatal("no admission")
			}
			w.writer.done.Wait()
			refs, err := w.journal.Pending()
			if err != nil || len(refs) != 1 {
				t.Fatal("no journal", err)
			}
			var saved storedDraft
			if _, err := db.Get("draft", w.draftKey, &saved); err != nil || saved.Submission != refs[0].ID {
				t.Fatal("draft not bound to the pending submission", err)
			}
			if failure == "after-admission" {
				db.Close()
			} else {
				w.input.Set("new words")
			}
			waitUI(t, w, tt, func() bool { return !w.sending.Peek() && w.view.Peek().LastResult.Status == "completed" })
			w.writer.done.Wait()
			refs, err = w.journal.Pending()
			if err != nil {
				t.Fatal(err)
			}
			if failure == "after-admission" {
				if len(refs) != 1 || w.flushRecovery() {
					t.Fatal("lost the receipt before the corresponding draft was cleared")
				}
			} else if len(refs) != 0 || w.input.Peek() != "new words" || !w.flushRecovery() {
				t.Fatal("acknowledgement consumed the next draft")
			}
		})
	}
}

func TestExplicitRetryAfterDesktopRestart(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		messageReply(rw, int(calls.Add(1)), "accepted")
	}))
	defer provider.Close()
	svc := testservice.Start(t, provider.URL)
	dir := t.TempDir()
	open := func() (*Window, *ui.Tester) {
		db, err := platform.OpenPrivate(dir)
		if err != nil {
			t.Fatal(err)
		}
		w := New(platform.Bundle{Core: svc.Core}, "test", svc.Workspace)
		w.usePrivate(db)
		tt := ui.NewTester(w.View, 1250, 830)
		return w, tt
	}
	w, tt := open()
	waitUI(t, w, tt, w.canSubmit)
	var s client.Session
	if err := w.peer.Call(t.Context(), "session.create", client.Params{"interactive": true}, &s); err != nil {
		t.Fatal(err)
	}
	w.selectSession(s.ID)
	waitUI(t, w, tt, func() bool { return w.canSubmit() && w.view.Peek() != nil })
	w.peer.Close()
	w.input.Set("retained after disconnect")
	w.send()
	var ref client.Reference
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		pending, err := w.journal.Pending()
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 1 {
			ref = pending[0]
			break
		}
		time.Sleep(time.Millisecond)
	}
	w.Close()
	tt.Close()
	if ref.ID == "" {
		t.Fatal("identity lost")
	}
	w, tt = open()
	defer tt.Close()
	defer w.Close()
	waitUI(t, w, tt, func() bool { return w.ready.Peek() && !w.checking.Peek() && len(w.receipts.Peek()) == 1 })
	if w.input.Peek() != "retained after disconnect" || calls.Load() != 0 || w.canSubmit() {
		t.Fatal("unsafe cold restore")
	}
	tt.Advance(400 * time.Millisecond)
	if err := tt.Click("Retry"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, w, tt, func() bool { return w.view.Peek() != nil && w.view.Peek().LastResult.Status == "completed" })
	receipt := client.Lookup(t.Context(), w.peer, ref)
	if receipt.Status != "accepted" || receipt.ExecutionID != w.view.Peek().LastResult.ExecutionID || calls.Load() != 1 || w.input.Peek() != "" {
		t.Fatal("retry did not reuse identity")
	}
}
