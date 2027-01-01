package workbench

import (
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (w *Window) findBar() {
	open, query, index := ui.NewSignal(false), ui.NewSignal(""), ui.NewSignal(0)
	found := ui.NewMemoFunc(func() []int {
		if !open.Get() || query.Get() == "" {
			return nil
		}
		needle := strings.ToLower(query.Get())
		var matches []int
		contains := func(text string) bool { return strings.Contains(strings.ToLower(text), needle) }
		for i, row := range w.rows.Get() {
			if row.text != nil && contains(row.text.Get()) || slices.ContainsFunc(row.tools, func(t *toolCall) bool { return contains(t.name) || contains(t.args) || contains(t.output) }) {
				matches = append(matches, i)
			}
		}
		return matches
	}, slices.Equal)
	bar := ui.FindBar(open, query, func() int { return len(found.Get()) }, index)
	ui.Shortcut(ui.Cmd, ui.KeyF, func() {
		if !w.findInPanel() {
			open.Set(true)
			bar.Focus()
		}
	})
	ui.Watch(func() int {
		i, matches := index.Get(), found.Get()
		if i < 0 || i >= len(matches) {
			return -1
		}
		return matches[i]
	}, func(i, _ int) {
		if i < 0 || i >= len(w.rows.Peek()) {
			w.reading.match.Set("")
			return
		}
		w.reading.match.Set(w.rows.Peek()[i].key)
		if l := w.reading.list; l != nil && l.Valid() {
			w.reading.manual = true
			l.ScrollTo(i, s.Start)
		}
	})
}

func (w *Window) findInPanel() bool {
	if st := w.tree.preview.Peek(); st != nil && w.panelVisible("files") && st.Focused() {
		st.Run(editor.Find)
		return true
	}
	if t := w.activeShell.Peek(); t != nil && t.focused && t.view.Valid() && w.panelVisible("terminal") {
		t.searching.Set(true)
		return true
	}
	return false
}
