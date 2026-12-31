package workbench

import (
	"slices"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo/ui"
)

type answer struct {
	row           *message
	id, execution string
	sequence      int64
}

func (w *Window) install(v *client.View) {
	rows := w.project(v)
	if old := w.view.Peek(); old != nil && old.Session.ID == v.Session.ID && v.Revision != old.Revision && len(rows) > 0 && len(v.Entries) > v.ReplaceFrom {
		last := rows[len(rows)-1]
		if last.role == "assistant" && !last.narration && last.offset >= v.ReplaceFrom {
			w.reading.answer(last.key)
		}
	}
	prev := w.stream
	w.stream = nil
	if d := v.Draft; d != nil && d.ID != "" && !committed(v, d.ID) {
		if prev != nil && prev.id == d.ID && prev.execution == d.ExecutionID {
			// An in-flight snapshot may trail live deltas, or abbreviate
			// an answer we already received in full.
			if d.Sequence > prev.sequence {
				prev.row.text.Set(d.Text)
				prev.sequence = d.Sequence
			}
			w.stream = prev
		} else {
			w.stream = newAnswer(d)
		}
		rows = append(rows, w.stream.row)
		w.reading.answer(w.stream.row.key)
	}
	w.rows.Set(rows)
}

func committed(v *client.View, id string) bool {
	return slices.ContainsFunc(v.Entries, func(entry client.Entry) bool { return entry.StreamID == id })
}

func newAnswer(d *client.Draft) *answer {
	m := &message{key: "stream/" + d.ID, streamID: d.ID, execution: d.ExecutionID, role: "assistant", text: ui.NewSignal(d.Text), done: ui.NewSignal(false)}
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
		if committed(v, s.StreamID) {
			return
		}
		if s.Sequence != 1 {
			w.subscription.Refresh()
			return
		}
		a = newAnswer(&client.Draft{ID: s.StreamID, ExecutionID: e.ExecutionID})
		w.stream = a
		w.reading.answer(a.row.key)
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
