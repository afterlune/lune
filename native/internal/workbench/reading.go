package workbench

import (
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type position struct {
	key    string
	offset float32
}

type reading struct {
	match        *ui.Signal[string]
	list         *ui.ListElement[*message, string]
	mounted      map[string]ui.Element
	saved        map[string]position
	restore      position
	anchor       string
	held, manual bool
}

func newReading() reading {
	return reading{match: ui.NewSignal(""), mounted: map[string]ui.Element{}, saved: map[string]position{}}
}

func (r *reading) track(m *message, row ui.ListRow) {
	el := row.Element()
	r.mounted[m.key] = el
	ui.OnCleanup(func() {
		if r.mounted[m.key] == el {
			delete(r.mounted, m.key)
		}
	})
}

func (w *Window) bookmark() {
	r := &w.reading
	if r.list == nil || !r.list.Valid() || w.draftKey == "" {
		return
	}
	if r.list.AtEnd() {
		delete(r.saved, w.draftKey)
		return
	}
	y := r.list.Bounds().Y
	for key, el := range r.mounted {
		if !el.Valid() {
			continue
		}
		b := el.Bounds()
		if b.Y <= y+1 && b.Y+b.H > y {
			r.saved[w.draftKey] = position{key, y - b.Y}
			return
		}
	}
}

func (r *reading) reset(key string) {
	r.anchor, r.held, r.manual = "", false, false
	r.restore = r.saved[key]
}
func (r *reading) answer(key string) {
	if !r.held && !r.manual {
		r.anchor = key
	}
}
func (r *reading) bottom() {
	r.anchor, r.held, r.manual = "", false, false
	r.restore = position{}
	if r.list != nil && r.list.Valid() {
		r.list.ScrollToEnd()
	}
}

// Let the list follow normal output. As soon as a growing answer reaches
// the top edge, anchor its first line. From there the reader owns scrolling.
func (w *Window) readFrame() {
	r := &w.reading
	l := r.list
	if l == nil || !l.Valid() {
		return
	}
	rows := w.rows.Peek()
	locate := func(key string) int { return slices.IndexFunc(rows, func(m *message) bool { return m.key == key }) }
	if r.restore.key != "" && len(rows) > 0 {
		pos := r.restore
		i := locate(pos.key)
		if i < 0 {
			r.restore = position{}
			return
		}
		el := r.mounted[pos.key]
		if !el.Valid() || el.Bounds().Y > l.Bounds().Y+1 {
			l.ScrollTo(i, s.Start)
			if el.Valid() && l.AtEnd() {
				r.restore = position{}
			}
			return
		}
		l.ScrollBy(pos.offset + el.Bounds().Y - l.Bounds().Y)
		r.manual = true
		r.restore = position{}
		return
	}
	if !l.AtEnd() {
		if !r.held {
			r.manual = true
		}
		return
	}
	if r.manual || r.held {
		r.anchor, r.held, r.manual = "", false, false
	}
	if r.anchor == "" {
		return
	}
	el := r.mounted[r.anchor]
	if !el.Valid() || el.Bounds().Y >= l.Bounds().Y-1 {
		return
	}
	if i := locate(r.anchor); i >= 0 {
		r.held = true
		l.ScrollTo(i, s.Start)
	}
}
