package workbench

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/afterlune/lune/desktop/internal/automation"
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
		tt := ui.NewTester(w.View, 1320, 860)
		waitUI(t, w, tt, w.canSubmit)
		return w, tt
	}
	w, tt := open()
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
