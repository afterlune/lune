package workbench

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/platform"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

type layoutPrefs struct {
	ContentWidth float32
	Pins         map[string]bool
	Collapsed    map[string]bool
	Alphabetic   bool
	Layouts      map[string]dockLayout
}

type studio struct {
	paneViews [2]ui.Element
	layoutPrefs
	narrow, trajectory *ui.Signal[bool]
	changed            *ui.Signal[int]
	folds              map[string]*ui.Signal[bool]
	trace              traceState
	dock               *ui.Signal[dockLayout]
	maximized          *ui.Signal[bool]
	ratio              *ui.Signal[float32]
	spaces             map[string]*spaceTools
}

func newStudio() studio {
	st := studio{narrow: ui.NewSignal(false), trajectory: ui.NewSignal(false), changed: ui.NewSignal(0), folds: map[string]*ui.Signal[bool]{}, trace: newTrace(), dock: ui.NewSignalFunc(dockLayout{}, nil), maximized: ui.NewSignal(false), ratio: ui.NewSignal(float32(50)), spaces: map[string]*spaceTools{}}
	st.Pins = map[string]bool{}
	st.Collapsed = map[string]bool{}
	st.Layouts = map[string]dockLayout{}
	return st
}
func (w *Window) loadLayout() {
	data, err := os.ReadFile(filepath.Join(w.profile, "layout.json"))
	if err != nil {
		return
	}
	p := &w.studio.layoutPrefs
	var saved layoutPrefs
	if json.Unmarshal(data, &saved) == nil && saved.Pins != nil && saved.Collapsed != nil && saved.Layouts != nil {
		*p = saved
	}
}
func (w *Window) saveLayout() {
	if w.desktop.window == nil {
		return
	}
	data, err := json.Marshal(w.studio.layoutPrefs)
	if err == nil {
		err = platform.WritePrivate(filepath.Join(w.profile, "layout.json"), data)
	}
	if err != nil {
		w.notice.Set(err.Error())
	}
}
func (w *Window) reviseLayout() {
	w.studio.changed.Set(w.studio.changed.Peek() + 1)
	w.saveLayout()
}
func (w *Window) contentWidth() float32 {
	_ = w.studio.changed.Get()
	width := w.size.Get().Width
	if !w.desktop.quick.Get() {
		if w.hideSidebar() || !w.sidebar.Get() {
			width -= 56
		} else {
			width -= w.desktop.sidebarWidth.Get()
		}
		if w.panel.Get() != "" {
			width -= w.width.Get()
		}
	}
	if x := w.studio.ContentWidth; x > 0 {
		return min(max(640, x), max(640, width-176))
	}
	return min(880, max(680, width*.64))
}
func (w *Window) disclosureState(key string) *ui.Signal[bool] {
	key = w.draftKey + "\x00" + key
	if f := w.studio.folds[key]; f != nil {
		return f
	}
	f := ui.NewSignal(w.desktop.prefs.Peek().Details)
	// Mounted rows keep their own signal. Bound the cache of past disclosures.
	if len(w.studio.folds) >= 2048 {
		clear(w.studio.folds)
	}
	w.studio.folds[key] = f
	return f
}
func (w *Window) showTrace(key string) {
	w.bookmark()
	w.studio.trace.focus.Set(key)
	if key != "" {
		w.studio.trace.anchor = ""
		w.studio.trace.query.Set("")
	}
	w.studio.trajectory.Set(true)
	w.refreshTrace()
}
func (w *Window) showChat(key string) {
	if key != "" {
		w.reading.saved[w.draftKey] = position{key: key}
		w.reading.match.Set(key)
	} else {
		w.reading.match.Set("")
	}
	w.reading.reset(w.draftKey)
	w.studio.trajectory.Set(false)
}
func (w *Window) viewTabs() {
	ui.Show(func() bool { return !w.desktop.quick.Get() && (w.selected.Get() != "" || w.studio.trajectory.Get()) }, func() {
		ui.Row().Style(s.Align(s.Center), s.Height(34), s.Gap(18), s.Padding(0, 20), s.BorderWidth(0, 0, 1, 0), s.BorderColor(line)).Children(func() {
			for i, name := range []string{"Chat", "Trajectory"} {
				active := func() bool { return w.studio.trajectory.Get() == (i == 1) }
				ui.Button(tr(name)).Label(tr(name)).Style(flat, s.FontSize(13), s.FontWeight(s.Medium), s.TextColor(quiet), s.Height(34), s.Radius(0), s.Padding(0, 5), s.When(active, s.TextColor(accent), s.BorderWidth(0, 0, 2, 0), s.BorderColor(accent))).OnClick(func() {
					if active() {
						return
					}
					if i == 0 {
						w.showChat("")
					} else {
						w.showTrace("")
					}
				})
			}
			var origin, initial float32
			ui.Box().Style(s.Width(9), s.Height(16), s.BorderWidth(0, 2), s.BorderColor(line), s.Margin(0, 4), s.Hover(s.BorderColor(accent))).Label(tr("Drag to adjust text width")).Tooltip(tr("Drag to adjust text width")).OnPointer(func(e ui.PointerEvent) {
				switch e.Kind {
				case ui.PointerPress:
					origin, initial = e.Window.X, w.contentWidth()
				case ui.PointerMove:
					if initial > 0 {
						w.studio.ContentWidth = max(640, initial+(e.Window.X-origin)*2)
						w.studio.changed.Set(w.studio.changed.Peek() + 1)
					}
				case ui.PointerRelease, ui.PointerCancel:
					initial = 0
					w.saveLayout()
				}
			})
			iconButton(tr("Jump to turn"), searchIcon, w.turnDirectory).Style(s.Width(26), s.Height(26))
			menuIcon(tr("Reading width"), moreIcon, func(m *ui.Menu) {
				for _, size := range []int{0, 640, 760, 880, 1040} {
					label := fmt.Sprint(size)
					if size == 0 {
						label = tr("Automatic")
					}
					m.Item(label).Checked(int(w.studio.ContentWidth) == size).OnClick(func() { w.studio.ContentWidth = float32(size); w.reviseLayout() })
				}
			})
			ui.Spacer()
			ui.Show(func() bool { return w.studio.trace.focus.Get() != "" && w.studio.trajectory.Get() }, func() {
				ui.Button(tr("All turns")).Style(flat, muted).OnClick(func() { w.studio.trace.focus.Set("") })
			})
		})
	})
}
func relativeTime(ms int64) string {
	if ms <= 0 {
		return ""
	}
	d := time.Since(time.UnixMilli(ms))
	switch {
	case d < time.Minute:
		return tr("Now")
	case d < time.Hour:
		return fmt.Sprintf(tr("%dm"), int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf(tr("%dh"), int(d.Hours()))
	default:
		return fmt.Sprintf(tr("%dd"), int(d.Hours()/24))
	}
}
func (w *Window) pin(m *ui.Menu, key string) {
	label := "Pin"
	if w.studio.Pins[key] {
		label = "Unpin"
	}
	m.Item(tr(label)).OnClick(func() {
		if w.studio.Pins[key] {
			delete(w.studio.Pins, key)
		} else {
			w.studio.Pins[key] = true
		}
		w.reviseLayout()
	})
}
func (w *Window) order(a, b, nameA, nameB string) int {
	if w.studio.Pins[a] != w.studio.Pins[b] {
		if w.studio.Pins[a] {
			return -1
		}
		return 1
	}
	if w.studio.Alphabetic {
		return strings.Compare(strings.ToLower(nameA), strings.ToLower(nameB))
	}
	return 0
}
func (w *Window) quote(text string) { w.addReference(reference{Title: tr("Quote"), Text: text}) }
func (w *Window) messageActions(m *message) {
	iconButton(tr("Quote"), quoteIcon, func() { w.quote(m.text.Peek()) }).Disabled(func() bool { return !w.canSubmit() }).Style(muted, s.Width(26), s.Height(26))
	iconButton(tr("Trajectory"), pulseIcon, func() { w.showTrace(m.key) }).Style(muted, s.Width(26), s.Height(26))
	menuIcon(tr("More"), moreIcon, func(menu *ui.Menu) {
		v := w.view.Peek()
		if v == nil {
			return
		}
		unavailable := !w.ready.Peek() || w.busy() || w.sending.Peek()
		menu.Item(tr("Fork through this message…")).Disabled(unavailable).OnClick(func() { w.forkThrough(m) })
		menu.Item(tr("Hand off to new session…")).Disabled(unavailable).OnClick(func() { w.transferMessage(m, false) })
		menu.Item(tr("Run again…")).Disabled(unavailable).OnClick(func() { w.transferMessage(m, true) })
		menu.Separator()
		w.sessionMenu(menu, v.Session)
	}).Style(muted, s.Width(26), s.Height(26))
}

var quoteIcon = shape("M4 5h6v8l-5 6M4 5v8h6M14 5h6v8l-5 6M14 5v8h6")

func (w *Window) selectableMessage() ui.Element {
	block := ui.Column().Selectable().CopyData(markdown.CopyData)
	return block.ContextMenu(func(m *ui.Menu) {
		var text []string
		for _, part := range block.SelectedTexts() {
			text = append(text, string([]rune(part.Text)[part.Start:part.End]))
		}
		selection := strings.Join(text, "\n")
		m.Item(tr("Copy")).Disabled(selection == "").OnClick(func() { w.ui.Clipboard().SetText(selection) })
		m.Item(tr("Quote")).Disabled(selection == "" || !w.canSubmit()).OnClick(func() { w.quote(selection) })
	})
}
func (w *Window) turnSummary(m *message) {
	label := func() string {
		task := w.studio.trace.log.Get().tasks[m.execution]
		if task.status == "" {
			return ""
		}
		if duration := task.duration(); duration > 0 {
			return tr(task.status) + " · " + elapsed(duration)
		}
		return tr(task.status)
	}
	ui.Show(func() bool { return label() != "" }, func() {
		ui.Button("").Label(tr("Show execution")).Style(flat, muted, s.AlignSelf(s.Start), s.Padding(5, 0), s.Gap(6)).OnClick(func() { w.showTrace(m.key) }).Children(func() {
			ui.Text(label)
			ui.Icon(rightIcon).Style(s.Width(12), s.Height(12))
		})
		ui.Divider()
	})
}
