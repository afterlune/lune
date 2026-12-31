package workbench

import (
	"github.com/afterlune/lune/desktop/internal/platform"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Starting without an enabled provider must not require a successful
// workspace connection. Settings use the service's independent request path.
func (w *Window) start() {
	ui.Column().Style(fill, s.Align(s.Center), s.Justify(s.Center), s.Gap(14), s.Padding(20)).Children(func() {
		ui.Text("Lune").Style(s.FontSize(32), strong)
		ui.Show(func() bool { return w.dir.Get() == "" }, func() {
			ui.Column().Style(s.Width(342), s.MaxWidth(s.Fill), s.Gap(6)).Children(func() {
				startAction(tr("Open workspace"), folderIcon, w.choose)
				startAction(tr("Open by path…"), terminalIcon, w.openPath)
				startAction(tr("Local settings"), settingsIcon, func() { w.localSettings("") })
				startAction(tr("Remote service"), terminalIcon, func() { w.remoteForm(platform.Remote{}, false) })
			})
		}, func() {
			ui.Show(func() bool { return w.status.Get() == "Disconnected" }, func() {
				ui.Text(tr("Check the selected workspace and model configuration.")).Style(muted)
				ui.Show(func() bool { return w.remote.Get() }, func() {
					ui.Button(tr("Remote service")).OnClick(func() { w.remoteForm(w.profileFor(w.target.endpoint), false) })
				}, func() {
					ui.PrimaryButton(tr("Local settings")).OnClick(func() { w.localSettings("") })
				})
			}, func() {
				ui.Text(func() string {
					if w.ready.Get() && w.selected.Get() == "" {
						return tr("What would you like to work on?")
					}
					return tr(w.status.Get())
				}).Style(muted)
				ui.Show(func() bool { return w.ready.Get() && w.selected.Get() == "" }, func() {
					ui.Row().Style(s.Gap(6)).Children(func() {
						ui.Button(tr("Commands")).Style(flat, s.Background(side)).OnClick(w.palette)
						ui.Button(tr("Review changes")).Style(flat, s.Background(side)).OnClick(func() { w.analyze("review", "") })
					})
				})
			})
		})
	})
}
func startAction(title string, icon *ui.SVG, fn func()) {
	ui.Button("").Label(title).OnClick(fn).Style(flat, s.Justify(s.Start), s.Padding(12, 16), s.Background(side), s.Gap(12)).Children(func() {
		ui.Icon(icon).Style(s.TextColor(accent), s.Width(18), s.Height(18))
		ui.Text(title).Style(s.Grow(1), ellipsis)
		ui.Text("›").Style(muted)
	})
}
