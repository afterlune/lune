package workbench

import (
	"path/filepath"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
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
	if w.ui == nil {
		w.ui = ui.Current()
	}
	w.ui.SetMenuPresentation(ui.PopoverMenus)
	ui.Shortcut(ui.Cmd, ui.KeyB, w.toggleSidebar)
	ui.Shortcut(ui.Cmd, ui.KeyK, w.palette)
	ui.Shortcut(ui.Cmd, ui.KeyN, w.newSession)
	ui.Shortcut(ui.Cmd, ui.KeyO, w.choose)
	ui.Shortcut(ui.Cmd, ui.KeyBackquote, func() {
		if w.target.dir != "" {
			w.toggle("terminal")
		}
	})
	root := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(canvas), s.FontSize(func() float32 { return float32(w.desktop.prefs.Get().BodySize) }))
	w.size = root.Size()
	root.Children(func() {
		ui.Split(w.desktop.sidebarWidth, w.navigation, func() {
			ui.Split(w.width, w.conversation, w.inspector).Second().Collapsed(func() bool { return w.panel.Get() == "" }).
				Limits(ui.SplitLimits{FirstMin: 402, SecondMin: 320}).Reset(500).Style(fill)
		}).Limits(ui.SplitLimits{FirstMin: 192, FirstMax: 380, SecondMin: 480}).Reset(248).
			Collapsed(func() bool { return w.desktop.quick.Get() || !w.sidebar.Get() || w.hideSidebar() }).Style(fill)
	})
	w.dialogs()
	if w.desktop.mounted {
		return
	}
	w.desktop.mounted = true
	w.ui.Post(func() {
		if w.desktop.startupError != "" {
			w.notice.Set(w.desktop.startupError)
		}
	})
	if w.initial == "" {
		w.loadSpaces(true)
	} else {
		w.ui.Post(func() {
			if w.life.Err() == nil {
				w.open(w.initial)
			}
		})
	}
}

func (w *Window) hideSidebar() bool { return w.panel.Get() != "" && w.size.Get().Width < 1130 }
func (w *Window) toggleSidebar() {
	if w.desktop.quick.Peek() {
		w.toggleQuick()
		return
	}
	if w.hideSidebar() {
		w.panel.Set("")
		w.sidebar.Set(true)
		return
	}
	w.sidebar.Set(!w.sidebar.Peek())
}

func (w *Window) panelMenu(m *ui.Menu) {
	m.Item(tr("Files")).OnClick(func() { w.openPanel("files") })
	m.Item(tr("Changes")).OnClick(func() { w.openPanel("changes") })
	m.Item(tr("Commands")).OnClick(func() { w.openPanel("commands") })
	if !w.remote.Peek() {
		m.Item(tr("Terminal")).OnClick(func() { w.openPanel("terminal") })
	}
}

func (w *Window) conversation() {
	area := ui.Column().Style(fill)
	size := area.Size()
	area.Children(func() {
		ui.Row().Style(bar).Children(func() {
			iconButton(tr("Sessions"), sidebarIcon, w.toggleSidebar)
			ui.Text(func() string {
				v := w.view.Get()
				if v != nil && v.Session.Title != "" {
					return v.Session.Title
				}
				if w.remote.Get() {
					return w.dir.Get()
				}
				if w.dir.Get() != "" {
					return filepath.Base(w.dir.Get())
				}
				return ""
			}).Style(strong, ellipsis, s.Grow(1))
			ui.Show(func() bool { return w.dir.Get() != "" }, func() {
				menuIcon(tr("Conversation actions"), moreIcon, func(m *ui.Menu) {
					if v := w.view.Peek(); v != nil {
						w.sessionMenu(m, v.Session)
						m.Separator()
					}
					w.sessionOptions(m)
					m.Separator()
					m.Item(tr("Session goal")).Disabled(w.blocked()).OnClick(w.goal)
					m.Submenu(tr("Analysis"), w.analysisMenu)
				})
				ui.Show(func() bool { return size.Get().Width >= 700 && !w.desktop.quick.Get() }, func() {
					menuIcon(tr("Review and diagnosis"), reviewIcon, w.analysisMenu)
					iconButton(tr("Goal"), goalIcon, w.goal).Disabled(w.blocked)
					iconButton(tr("Workspace files"), folderIcon, func() { w.toggle("files") })
					iconButton(tr("Processes"), processIcon, func() { w.toggle("commands") })
					iconButton(tr("Changes"), changesIcon, func() { w.toggle("changes") })
					ui.Show(func() bool { return !w.remote.Get() }, func() { iconButton(tr("Terminal"), terminalIcon, func() { w.toggle("terminal") }) })
				}, func() { menuIcon(tr("Panels"), sidebarIcon, w.panelMenu) })

			})
		})
		ui.Divider()
		w.analysisBar()
		w.findBar()
		w.history()
		w.taskBar()
		ui.Show(func() bool { return w.credentialWarning.Get() != "" }, func() { ui.Text(w.credentialWarning).Style(muted, s.Padding(8, 18)) })
		ui.Show(func() bool { return w.notice.Get() != "" }, func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(10), s.Background(side), s.Padding(8, 16)).Children(func() {
				ui.Text(w.notice).Selectable().Style(s.Grow(1), s.MaxLines(4))
				iconButton(tr("Dismiss"), closeIcon, func() { w.notice.Set("") })
			})
		})
		ui.Show(func() bool { return w.dir.Get() != "" }, func() {
			w.composer()
		})
	})
}
