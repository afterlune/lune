package workbench

import (
	"strings"

	"github.com/afterlune/lune/desktop/internal/platform"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var (
	sparkIcon    = shape("M10 3l2.3 6.7L19 12l-6.7 2.3L10 21l-2.3-6.7L1 12l6.7-2.3ZM19 2v6m-3-3h6M20 17v4m-2-2h4")
	sunIcon      = shape("M16 12a4 4 0 1 1-8 0 4 4 0 1 1 8 0M12 2v2m0 16v2M2 12h2m16 0h2M5 5l1 1m12 12 1 1M5 19l1-1M18 6l1-1")
	moonIcon     = shape("M21 13a9 9 0 1 1-10-10 8 8 0 0 0 10 10Z")
	monitorIcon  = shape("M3 4h18v13H3ZM8 21h8M12 17v4")
	lockIcon     = shape("M5 10h14v11H5ZM8 10V7a4 4 0 0 1 8 0v3")
	openIcon     = shape("M3 18V5h7l2 2h7v3M3 19l3-8h16l-3 8Z")
	diagonalIcon = shape("M6 18 18 6M7 6h11v11")
	field        = s.Of(s.Height(36), s.FontSize(13), s.PlaceholderColor(quiet), s.Background(canvas), s.BorderColor(heavyLine), s.Radius(8), s.FocusWithin(s.BorderColor(accent)))
)

func (w *Window) themePicker() {
	ui.Button("").Label(tr("Theme")).Menu(func(m *ui.Menu) {
		for _, mode := range []string{"system", "light", "dark"} {
			m.Item(themeName(mode)).Checked(w.desktop.prefs.Peek().Theme == mode).OnClick(func() { w.run("/theme", mode) })
		}
	}).Style(flat, s.Background(canvas), s.BorderWidth(1), s.BorderColor(line), s.Height(32), s.Width(94), s.Padding(0, 8), s.Gap(5), s.TextColor(secondary)).Children(func() {
		ui.Icon(func() *ui.SVG {
			switch w.desktop.prefs.Get().Theme {
			case "dark":
				return moonIcon
			case "light":
				return sunIcon
			}
			return monitorIcon
		}).Style(s.Width(15), s.Height(15))
		ui.Text(func() string { return themeName(w.desktop.prefs.Get().Theme) }).Style(s.Grow(1), s.TextColor(ink), s.FontSize(12.5))
		ui.Icon(downIcon).Style(s.Width(12), s.Height(12))
	})
}

func themeName(mode string) string {
	switch mode {
	case "dark":
		return tr("Dark")
	case "light":
		return tr("Light")
	}
	return tr("System")
}

func (w *Window) home() {
	remote, dir := ui.NewSignal(false), ui.NewSignal("")
	open := func() {
		if err := w.openFolder(dir.Peek()); err != nil {
			w.notice.Set(err.Error())
		}
	}
	ui.Column().Style(fill).Children(func() {
		ui.Row().Style(s.Height(64), s.Padding(0, 24), s.Gap(9), s.Align(s.Center)).Children(func() {
			ui.Spacer()
			w.themePicker()
		})
		ui.ScrollView().Style(fill).Children(func() {
			ui.Column().Style(s.MinHeight(func() float32 { return max(0, w.size.Get().Height-132) }), s.Align(s.Center), s.Justify(s.Center), s.Padding(10, 12)).Children(func() {
				ui.Column().Style(s.Width(500), s.MaxWidth(s.Fill), s.Radius(28), s.Padding(28, 33.5, 29, 33.5)).Children(func() {
					ui.Icon(moonIcon).Style(s.Width(34), s.Height(34), s.TextColor(accent), s.AlignSelf(s.Center))
					ui.Text(tr("Open a workspace")).Style(s.FontSize(23), strong, s.TextAlign(s.Center), s.Margin(12, 0, 24, 0))
					ui.Row().Style(s.Padding(4), s.Height(43), s.Gap(4), s.Background(soft), s.Radius(9), s.BorderWidth(.5), s.BorderColor(hairline), s.Margin(0, 0, 15, 0)).Children(func() {
						tab := func(label string, icon *ui.SVG, mode bool) {
							ui.Button("").Label(label).Style(flat, s.Grow(1), s.Basis(0), s.Gap(6), s.TextColor(secondary), s.Radius(7), s.When(func() bool { return remote.Get() == mode }, s.Background(canvas), s.TextColor(ink), s.Shadow(s.BoxShadow{Y: 1, Blur: 3, Color: line}))).OnClick(func() { remote.Set(mode); w.notice.Set("") }).Children(func() {
								ui.Icon(icon).Style(s.Width(16), s.Height(16))
								ui.Text(label).Style(s.FontSize(13), s.FontWeight(s.Medium))
							})
						}
						tab(tr("This computer"), monitorIcon, false)
						tab(tr("Remote Core"), remoteIcon, true)
					})
					ui.Show(remote, func() {
						if len(w.remotes) > 0 {
							ui.Button(tr("Remote services")).Menu(w.remoteMenu).Style(s.Margin(0, 0, 10, 0))
						}
						body, _ := w.remoteFields(platform.Remote{}, true)
						ui.Column().Style(s.Gap(10.5)).Children(body)
					}, func() {
						ui.Show(func() bool { return len(w.nav.spaces.Get()) > 0 }, func() {
							ui.Button(tr("Workspaces")).Menu(w.workspaceMenu).Style(s.Margin(0, 0, 10, 0))
						})
						ui.Text(tr("Workspace folder")).Style(s.FontSize(13), s.FontWeight(s.Medium), s.TextColor(secondary))
						ui.Row().Style(s.Gap(7), s.Align(s.Center), s.Margin(6, 0)).Children(func() {
							ui.TextInput(dir).Placeholder(tr("Choose a workspace folder")).OnSubmit(open).Label(tr("Workspace path")).Style(field, s.Grow(1), s.MinWidth(0))
							iconButton(tr("Open workspace"), openIcon, func() { w.pickFolder(func(path string) { dir.Set(path); w.notice.Set("") }) }).Style(s.Width(39), s.Height(32), s.BorderWidth(1), s.BorderColor(line))
						})
						ui.Text(tr("Core uses your desktop settings. Sessions are stored in your Lune user data directory.")).Style(muted, s.FontSize(11.5), s.LineHeight(1.32))
						ui.Button(tr("Settings")).Label(tr("Local settings")).Style(s.AlignSelf(s.Start), s.Height(32), s.Padding(0, 12), s.Margin(12, 0, 14, 0), s.FontSize(13)).OnClick(func() { w.localSettings("") })
						ui.Button("").Label(tr("Connect to Core")).Style(actionStyle, s.Gap(7)).Disabled(func() bool { return strings.TrimSpace(dir.Get()) == "" }).OnClick(open).Children(func() {
							ui.Icon(sendIcon).Style(s.Width(16), s.Height(16))
							ui.Text(tr("Open workspace"))
						})
					})
					w.noticeBar()
				})
			})
		})
	})
}

func (w *Window) welcome() bool {
	if !w.ready.Get() || len(w.rows.Get()) != 0 || w.busy() || w.desktop.quick.Get() || w.size.Get().Height < 500 {
		return false
	}
	v := w.view.Get()
	return v == nil || len(v.Pending) == 0 && v.Goal == nil && v.LastResult.Status == ""
}

func (w *Window) start() {
	ui.Column().Style(fill, s.Align(s.Center), s.Justify(s.Center), s.Gap(10)).Children(func() {
		ui.Show(w.welcome, func() {
			ui.Spacer()
			ui.Row().Style(s.Align(s.Center), s.Gap(10), s.Margin(0, 0, 10, 0)).Children(func() {
				ui.Icon(moonIcon).Style(s.Width(33), s.Height(33), s.TextColor(accent))
				ui.Text("Lune").Style(strong, s.FontSize(28))
			})
			ui.Text(tr("What would you like to work through?")).Style(s.FontSize(21), s.FontWeight(s.Medium), s.LetterSpacing(-.52), s.TextAlign(s.Center))
		}, func() {
			ui.Text(func() string { return tr(w.status.Get()) }).Style(muted)
			ui.Show(func() bool { return w.status.Get() == "Authorization required" }, func() {
				ui.Button(tr("Update access token")).OnClick(w.updateRemoteCredential)
			})
			ui.Show(func() bool { return w.status.Get() == "Disconnected" }, func() {
				ui.Button(tr("Settings")).OnClick(func() {
					if w.remote.Peek() {
						w.remoteForm(w.profileFor(w.target.endpoint), false)
					} else {
						w.localSettings("")
					}
				})
			})
		})
	})
}
