package workbench

import (
	"fmt"
	"slices"

	shell "github.com/afterlune/lune/desktop/internal/terminal"
	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type console struct {
	number int
	term   *terminal.Terminal
	exited *ui.Signal[bool]
}

func (w *Window) closeShells() {
	for _, tab := range w.shells.Peek() {
		tab.term.Close()
	}
}

func (w *Window) newShell(replace *console) {
	if w.target.dir == "" || w.target.endpoint != "" {
		w.notice.Set(tr("Terminals require a local workspace"))
		return
	}
	if err := terminal.Load(); err != nil {
		w.notice.Set(err.Error())
		return
	}
	conn, err := shell.Open(w.bundle.PTY, w.target.dir)
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	t, err := terminal.New(terminal.Options{Conn: conn, NoClipboardWrite: true})
	if err != nil {
		conn.Close()
		w.notice.Set(err.Error())
		return
	}
	tabs := slices.Clone(w.shells.Peek())
	tab := &console{term: t, exited: ui.NewSignal(false)}
	if i := slices.Index(tabs, replace); i >= 0 {
		tab.number = replace.number
		tabs[i] = tab
		replace.term.Close()
	} else {
		w.termCount++
		tab.number = w.termCount
		tabs = append(tabs, tab)
	}
	w.shells.Set(tabs)
	w.activeShell.Set(tab)
	ctx := w.workspace
	go func() {
		select {
		case <-ctx.Done():
		case <-t.Done():
			w.post(ctx, func() { tab.exited.Set(true) })
		}
	}()
}

func (w *Window) removeShell(tab *console) {
	tabs := slices.Clone(w.shells.Peek())
	i := slices.Index(tabs, tab)
	if i < 0 {
		return
	}
	tabs = slices.Delete(tabs, i, i+1)
	w.shells.Set(tabs)
	if len(tabs) == 0 {
		w.activeShell.Set(nil)
		w.panel.Set("")
	} else if w.activeShell.Peek() == tab {
		w.activeShell.Set(tabs[min(i, len(tabs)-1)])
	}
	tab.term.Close()
}

func (w *Window) terminals() {
	ui.Row().Style(s.Padding(5, 9), s.Gap(4), s.Align(s.Center)).Children(func() {
		ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Overflow(s.ScrollX), s.Gap(4)).Children(func() {
			ui.Dynamic(func() {
				for _, tab := range w.shells.Get() {
					ui.Row().Style(s.NoShrink(true), s.Align(s.Center), s.Radius(7), s.When(func() bool { return w.activeShell.Get() == tab }, s.Background(tint))).Children(func() {
						ui.Button(fmt.Sprintf(tr("Shell %d"), tab.number)).Style(flat).OnClick(func() { w.activeShell.Set(tab) })
						iconButton(fmt.Sprintf(tr("Close shell %d"), tab.number), closeIcon, func() { w.removeShell(tab) }).Style(s.Width(20), s.Height(20))
					})
				}
			})
		})
		iconButton(tr("New terminal"), plusIcon, func() { w.newShell(nil) })
		menuIcon(tr("Terminal actions"), moreIcon, func(m *ui.Menu) {
			tab := w.activeShell.Peek()
			if tab == nil {
				return
			}
			m.Item(tr("Clear screen")).OnClick(func() { tab.term.ClearScreen() })
			m.Item(tr("Copy screen")).OnClick(func() { w.ui.Clipboard().SetText(tab.term.Text()) })
			m.Item(tr("Restart…")).OnClick(func() {
				if tab.exited.Peek() {
					w.newShell(tab)
					return
				}
				w.confirm(tr("Restart terminal"), tr("End the current shell and its processes?"), tr("Restart"), func() { w.newShell(tab) })
			})
		})
	})
	ui.DynamicOn(w.activeShell.Get, func(tab *console) {
		if tab == nil {
			return
		}
		ui.Show(tab.exited, func() {
			ui.Row().Style(s.Align(s.Center), s.Padding(4, 10), s.Gap(8)).Children(func() {
				ui.Text(tr("Shell exited")).Style(muted)
				ui.Button(tr("Restart")).OnClick(func() { w.newShell(tab) })
			})
		})
		terminal.View(tab.term).Style(fill).Focus()
	})
}
