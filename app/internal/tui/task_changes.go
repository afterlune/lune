package tui

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/afterlune/lune/app/internal/taskdiff"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/afterlune/lune/app/internal/workspacereview"
)

type taskCursor struct {
	id, after, next string
	prev            *taskCursor
}
type taskDiffMsg struct {
	page       taskdiff.Page
	cursor     taskCursor
	from       *taskCursor
	back       bool
	generation uint64
	err        error
}

func (m *tuiModel) loadTaskDiff(cursor taskCursor, back bool) (tea.Model, tea.Cmd) {
	client, id, generation := m.client, m.sessionID, m.bindingGeneration
	from := m.modals.diff.task
	if !m.modals.diff.open {
		from = nil
	}
	return m, func() tea.Msg {
		p, err := client.TaskChanges(context.Background(), id, cursor.id, cursor.after, 0)
		return taskDiffMsg{page: p, cursor: cursor, from: from, back: back, generation: generation, err: err}
	}
}

func (m *tuiModel) handleTaskDiff(msg taskDiffMsg) (tea.Model, tea.Cmd) {
	if !m.matchesBinding(msg.generation) || msg.from != nil && (!m.modals.diff.open || m.modals.diff.task != msg.from) {
		return m, nil
	}
	if msg.err != nil {
		m.addSystemEntry(terminaltext.Sanitize(msg.err.Error()))
		return m, nil
	}
	p := msg.page
	if msg.from == nil || len(p.Files) == 0 {
		m.addSystemEntry(workspacereview.TaskSummary(p))
	}
	if len(p.Files) == 0 {
		return m, nil
	}
	msg.cursor.id, msg.cursor.next = p.ExecutionID, p.Next
	d := diffModalState{open: true, task: &msg.cursor}
	for _, f := range p.Files {
		path := terminaltext.Sanitize(f.Path)
		lines := workspacereview.TaskFileLines(f)
		if p.Unverified {
			lines[0] += " · Some writes unverified"
		}
		d.files = append(d.files, DiffFile{Path: path, Lines: lines, RawDiff: path + "\n" + strings.Join(lines, "\n"), Additions: f.Added, Deletions: f.Removed, NoStats: f.Omitted != ""})
	}
	if msg.back {
		d.fileIndex = len(d.files) - 1
	}
	m.modals.open()
	m.modals.diff = d
	m.updateLayout()
	return m, nil
}
