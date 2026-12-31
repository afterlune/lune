package workbench

import (
	"slices"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/egoist/mygo/ui"
)

type answer struct {
	row           *message
	id, execution string
	sequence      int64
}

func (w *Window) install(v *client.View) {
	// Keep the installed prefix, even for updates containing only task state.
	rows := w.rows.Peek()
	if w.stream != nil && len(rows) > 0 && rows[len(rows)-1] == w.stream.row {
		rows = rows[:len(rows)-1]
	}
	n := len(rows)
	for n > 0 && rows[n-1].offset >= v.ReplaceFrom {
		n--
	}
	rows = slices.Clip(rows[:n])
	for i := v.ReplaceFrom; i < len(v.Entries); i++ {
		e := v.Entries[i]
		if e.Item.Type != "message" || (e.Item.Role != "user" && e.Item.Role != "assistant") {
			continue
		}
		rows = append(rows, &message{key: e.ID, role: e.Item.Role, offset: i, text: ui.NewSignal(content(e.Item.Content)), done: ui.NewSignal(true)})
	}
	w.stream = nil
	if d := v.Draft; d != nil && d.ID != "" {
		w.stream = newAnswer(d)
		rows = append(rows, w.stream.row)
	}
	w.rows.Set(rows)
}

func newAnswer(d *client.Draft) *answer {
	m := &message{key: "draft/" + d.ID, role: "assistant", text: ui.NewSignal(d.Text), done: ui.NewSignal(false)}
	return &answer{row: m, id: d.ID, execution: d.ExecutionID, sequence: d.Sequence}
}

func (w *Window) delta(e client.Event) {
	s := e.Stream
	if s == nil || s.Type != "text_delta" || (e.AgentID != "" && e.AgentID != "lead") || (s.Purpose != "" && s.Purpose != "main") || s.StreamID == "" || s.Sequence <= 0 {
		return
	}
	v := w.view.Peek()
	if v == nil || e.ExecutionID == "" || v.State.Task.ExecutionID != e.ExecutionID {
		w.subscription.Refresh()
		return
	}
	a := w.stream
	if a == nil {
		if slices.ContainsFunc(v.Entries, func(entry client.Entry) bool { return entry.StreamID == s.StreamID }) {
			return
		}
		if s.Sequence != 1 {
			w.subscription.Refresh()
			return
		}
		a = newAnswer(&client.Draft{ID: s.StreamID, ExecutionID: e.ExecutionID})
		w.stream = a
		w.rows.Set(append(w.rows.Peek(), a.row))
	}
	if a.id != s.StreamID || a.execution != e.ExecutionID || s.Sequence > a.sequence+1 {
		w.subscription.Refresh()
		return
	}
	if s.Sequence <= a.sequence {
		return
	}
	a.row.text.Set(a.row.text.Peek() + s.Delta)
	a.sequence = s.Sequence
}
