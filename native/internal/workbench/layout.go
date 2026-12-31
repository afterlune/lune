package workbench

import (
	"fmt"
	"path/filepath"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

var (
	fill     = s.Of(s.Grow(1), s.MinWidth(0), s.MinHeight(0))
	ellipsis = s.Of(s.NoWrap(true), s.MaxLines(1), s.Ellipsis("…"), s.MinWidth(0))
	muted    = s.Of(s.TextColor(s.Palette.TextMuted), s.FontSize(12))
	strong   = s.FontWeight(s.Bold)
	tint     = s.LightDark(s.Hex("#e5efed"), s.Hex("#223937"))
	accent   = s.LightDark(s.Hex("#126459"), s.Hex("#88d8c8"))
	canvas   = s.LightDark(s.Hex("#ffffff"), s.Hex("#16181b"))
	side     = s.LightDark(s.Hex("#f5f6f7"), s.Hex("#1d2024"))
	subtle   = s.LightDark(s.Hex("#e9ecee"), s.Hex("#292d32"))
	flat     = s.Of(s.Background(s.Hex("#00000000")), s.BorderWidth(0), s.Radius(7), s.Padding(7, 10), s.Hover(s.Background(subtle)))
	bar      = s.Of(s.Height(56), s.Align(s.Center), s.Gap(6), s.Padding(0, 16))
)

var plusIcon = shape("M5 12h14M12 5v14")

func shape(path string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" width="24" height="24" xmlns="http://www.w3.org/2000/svg"><path fill="none" stroke="#000" stroke-linecap="round" stroke-linejoin="round" stroke-width="1.7" d="` + path + `"/></svg>`))
}

var (
	sidebarIcon  = shape("M5 4h14q2 0 2 2v12q0 2-2 2H5q-2 0-2-2V6q0-2 2-2ZM9 4v16")
	folderIcon   = shape("M3 8V6q0-2 2-2h5l2 2h7q2 0 2 2v10q0 2-2 2H5q-2 0-2-2V8h18")
	terminalIcon = shape("M4 6l6 6-6 6M12 18h8")
	changesIcon  = shape("M9 5h10q2 0 2 2v12q0 2-2 2H9q-2 0-2-2V7q0-2 2-2ZM3 16V5q0-3 3-3h10M11 10h6M11 16h6M14 13v6")
	closeIcon    = shape("M6 6l12 12M18 6L6 18")
)

func iconButton(name string, icon *ui.SVG, click func()) ui.Element {
	return ui.Button("").Label(name).Tooltip(name).OnClick(click).Style(flat, s.Width(31), s.Height(31), s.Padding(0), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
		ui.Icon(icon).Style(s.Width(17), s.Height(17))
	})
}

func (w *Window) View() {
	w.ui = ui.Current()
	ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(canvas), s.FontSize(14)).Children(func() {
		ui.Split(ui.NewSignal(float32(248)), w.navigation, func() {
			ui.Split(w.width, w.conversation, w.inspector).Second().Collapsed(func() bool { return w.panel.Get() == "" }).
				Limits(ui.SplitLimits{FirstMin: 360, SecondMin: 300}).Reset(500).Style(fill)
		}).Limits(ui.SplitLimits{FirstMin: 192, FirstMax: 380, SecondMin: 480}).Reset(248).
			Collapsed(func() bool { return !w.sidebar.Get() }).Style(fill)
	})
	if w.initial != "" {
		w.ui.Post(func() {
			if w.life.Err() == nil {
				w.open(w.initial)
			}
		})
	}
}

func (w *Window) navigation() {
	ui.Column().Style(fill, s.Background(side)).Children(func() {
		ui.Row().Style(bar).Children(func() {
			ui.Text("Lune").Style(s.FontSize(18), strong)
			ui.Spacer()
			iconButton("New session", plusIcon, func() { w.selectSession("") }).Disabled(func() bool { return !w.ready.Get() && w.status.Get() != "Disconnected" })
			iconButton("Open workspace", folderIcon, w.choose)
		})
		ui.Show(func() bool { return w.dir.Get() != "" }, func() {
			ui.Text(func() string { return filepath.Base(w.dir.Get()) }).Style(s.Padding(10, 16), strong, ellipsis).Tooltip(w.dir)
			ui.List(w.sessions, func(item client.Session) string { return item.ID }, func(item client.Session, _ ui.ListRow) {
				title := item.Title
				if title == "" {
					title = "New session"
				}
				ui.Button("").Label(title).Style(flat, s.Grow(1), s.Justify(s.Start), s.MinWidth(0), s.Padding(9, 12),
					s.When(func() bool { return w.selected.Get() == item.ID }, s.Background(tint), s.TextColor(accent))).
					OnClick(func() { w.selectSession(item.ID) }).Children(func() { ui.Text(title).Style(ellipsis).TooltipTruncated() })
			}).RowStyle(s.Padding(1, 8)).Style(fill)
		}, func() { ui.Spacer() })
		ui.Text(w.status).Style(muted, s.Padding(14, 18))
	})
}

func (w *Window) conversation() {
	ui.Column().Style(fill).Children(func() {
		ui.Row().Style(bar).Children(func() {
			iconButton("Sessions", sidebarIcon, func() { w.sidebar.Set(!w.sidebar.Peek()) })
			ui.Text(func() string {
				v := w.view.Get()
				if v != nil && v.Session.Title != "" {
					return v.Session.Title
				}
				if w.dir.Get() != "" {
					return filepath.Base(w.dir.Get())
				}
				return ""
			}).Style(strong, ellipsis, s.Grow(1))
			ui.Show(func() bool { return w.dir.Get() != "" }, func() {
				iconButton("Changes", changesIcon, func() { w.toggle("changes") })
				ui.Show(func() bool { return !w.remote.Get() }, func() { iconButton("Terminal", terminalIcon, func() { w.toggle("terminal") }) })
			})
		})
		ui.Divider()
		w.history()
		ui.Show(func() bool { return w.notice.Get() != "" }, func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(10), s.Background(side), s.Padding(8, 16)).Children(func() {
				ui.Text(w.notice).Selectable().Style(s.Grow(1), s.MaxLines(4))
				iconButton("Dismiss", closeIcon, func() { w.notice.Set("") })
			})
		})
		ui.Show(func() bool { return w.dir.Get() != "" }, func() {
			w.composer()
		})
	})
}

func (w *Window) inspector() {
	ui.Column().Style(fill).Children(func() {
		ui.Row().Style(bar).Children(func() {
			ui.Text(func() string {
				if w.panel.Get() == "terminal" {
					return "Terminal"
				}
				return "Changes"
			}).Style(strong)
			ui.Spacer()
			iconButton("Hide panel", closeIcon, func() { w.panel.Set("") })
		})
		ui.Divider()
		ui.DynamicOn(w.panel.Get, func(panel string) {
			switch panel {
			case "changes":
				w.diff()
			case "terminal":
				if t := w.term.Peek(); t != nil {
					terminal.View(t).Style(fill).Focus()
				}
			}
		})
	})
}

func (w *Window) diff() {
	ui.Dynamic(func() {
		changes := w.changes.Get()
		if changes == nil || len(changes.Files) == 0 {
			ui.Text("No confirmed file changes").Style(s.Padding(20), muted)
			return
		}
		if changes.Unverified {
			ui.Text("Some changes cannot be attributed to this task.").Style(muted, s.Padding(8, 16))
		}
		for i, file := range changes.Files {
			ui.Button("").Label(file.Path).Style(flat, s.Justify(s.Start), s.Gap(10), s.When(func() bool { return w.file.Get() == i }, s.Background(tint))).OnClick(func() { w.file.Set(i) }).Children(func() {
				ui.Text(file.Path).Style(ellipsis, s.Grow(1))
				ui.Text(fmt.Sprintf("+%d  −%d", file.Added, file.Removed)).Style(muted)
			})
		}
		ui.DynamicOn(w.file.Get, func(i int) {
			if i < 0 || i >= len(changes.Files) {
				return
			}
			f := changes.Files[i]
			p, ok := patch(f)
			if !ok {
				ui.Text("Preview unavailable · "+f.Omitted).Style(muted, s.Padding(16))
				return
			}
			if f.Truncated {
				ui.Text("Partial preview").Style(muted, s.Padding(8, 16))
			}
			state := &editor.DiffState{}
			state.SetPatch(p)
			editor.DiffView(state).Style(fill)
		})
	})
}
