package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

func TestTaskDiffViewer(t *testing.T) {
	m := newTUIModel(nil, nil, "session")
	p := taskdiff.Page{ExecutionID: "execution", Status: "paused", Unverified: true, Files: []taskdiff.File{{Path: "a", Kind: "created", Truncated: true}}, Next: "a"}
	msg := taskDiffMsg{page: p, generation: m.bindingGeneration + 1}
	m.handleTaskDiff(msg)
	if m.modals.diff.open {
		t.Fatal("opened stale diff")
	}
	msg.generation = m.bindingGeneration
	m.handleTaskDiff(msg)
	d := m.modals.diff
	if !d.open || d.task.next != "a" || !strings.Contains(d.files[0].RawDiff, "truncated") || !strings.Contains(d.files[0].RawDiff, "unverified") {
		t.Fatalf("lost file status %+v", d)
	}
	if _, cmd := m.handleDiffModalKeyPress(tea.KeyPressMsg{}, "tab"); cmd == nil {
		t.Fatal("missing page command")
	}
	m.modals.close()
	msg.from = d.task
	m.handleTaskDiff(msg)
	if m.modals.diff.open {
		t.Fatal("reopened dismissed pager")
	}
}
