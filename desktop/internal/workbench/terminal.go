package workbench

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	shell "github.com/afterlune/lune/desktop/internal/terminal"
	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type terminalPair struct {
	first, second *console
	across        bool
}
type console struct {
	activity              *ui.Signal[terminal.ShellPhase]
	name                  *ui.Signal[string]
	dir, shell            string
	font                  terminal.Font
	searching             *ui.Signal[bool]
	query                 *ui.Signal[string]
	matches               *ui.Signal[terminal.SearchStatus]
	focused, focusOnMount bool
	view                  ui.Element
	number                int
	term                  *terminal.Terminal
	exited                *ui.Signal[bool]
}

func (w *Window) newShell(replace *console) {
	if replace != nil {
		w.startShell(replace, replace.dir, replace.shell)
		return
	}
	w.startShell(nil, "", "")
}
func (w *Window) startShell(replace *console, dir, exe string) {
	if w.target.dir == "" || w.target.endpoint != "" {
		w.notice.Set(tr("Terminals require a local workspace"))
		return
	}
	if err := terminal.Load(); err != nil {
		w.notice.Set(err.Error())
		return
	}
	if w.peer.Workspace() == nil {
		return
	}
	cwd, err := w.peer.Workspace().Directory(dir)
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	conn, err := shell.OpenShell(w.bundle.PTY, cwd, exe)
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	tab := &console{activity: ui.NewSignal(terminal.ShellUnknown), dir: dir, shell: exe, name: ui.NewSignal(""), exited: ui.NewSignal(false), searching: ui.NewSignal(false), query: ui.NewSignal(""), matches: ui.NewSignal(terminal.SearchStatus{}), font: terminal.Font{Family: "SFMono-Regular, JetBrains Mono, Cascadia Code, Menlo, Consolas, monospace", Size: 13, LineHeight: 1.35}}
	t, err := terminal.New(terminal.Options{
		Conn: conn, NoClipboardWrite: true, CopyVisibleOnly: true, Scrollback: 5000,
		OnShellStatus: func(status terminal.ShellStatus) { w.post(w.life, func() { tab.activity.Set(status.Phase) }) },
		Font:          tab.font, OnSearch: func(s terminal.SearchStatus) { tab.matches.Set(s) },
		Theme: lightTerminal, DarkTheme: darkTerminal,
	})
	if err != nil {
		conn.Close()
		w.notice.Set(err.Error())
		return
	}
	tabs := slices.Clone(w.shells.Peek())
	tab.term = t
	if i := slices.Index(tabs, replace); i >= 0 {
		tab.number = replace.number
		tab.name.Set(replace.name.Peek())
		pair := w.splitShell.Peek()
		if pair.first == replace {
			pair.first = tab
		}
		if pair.second == replace {
			pair.second = tab
		}
		w.splitShell.Set(pair)
		tabs[i] = tab
		replace.term.Close()
	} else {
		w.termCount++
		tab.number = w.termCount
		tabs = append(tabs, tab)
	}
	w.shells.Set(tabs)
	if replace == nil {
		tab.name.Set(fmt.Sprintf(tr("Shell %d"), tab.number))
	}
	w.selectShell(tab)
	if dir != "" {
		w.activateTab("terminal")
	}
	ctx := w.life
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
	pair := w.splitShell.Peek()
	if pair.first == tab || pair.second == tab {
		w.splitShell.Set(terminalPair{})
		if pair.first == tab {
			w.activeShell.Set(pair.second)
		} else {
			w.activeShell.Set(pair.first)
		}
	}
	tabs = slices.Delete(tabs, i, i+1)
	w.shells.Set(tabs)
	if len(tabs) == 0 {
		w.activeShell.Set(nil)
		w.removeTab("terminal")
	} else if w.activeShell.Peek() == tab {
		w.activeShell.Set(tabs[min(i, len(tabs)-1)])
	}
	tab.term.Close()
}

func (w *Window) selectShell(tab *console) {
	if tab == nil {
		return
	}
	pair := w.splitShell.Peek()
	if pair.first != nil && tab != pair.first && tab != pair.second {
		if w.activeShell.Peek() == pair.first {
			pair.first = tab
		} else {
			pair.second = tab
		}
		w.splitShell.Set(pair)
	}
	w.activeShell.Set(tab)
	if tab.view.Valid() {
		tab.view.Focus()
	} else {
		tab.focusOnMount = true
	}
}
func (w *Window) splitTerminal(across bool) {
	current := w.activeShell.Peek()
	if current == nil {
		return
	}
	pair := w.splitShell.Peek()
	if pair.first != nil {
		if pair.across == across {
			w.splitShell.Set(terminalPair{})
		} else {
			pair.across = across
			w.splitShell.Set(pair)
		}
		return
	}
	var other *console
	for _, tab := range w.shells.Peek() {
		if tab != current {
			other = tab
			break
		}
	}
	if other == nil {
		w.startShell(nil, current.dir, current.shell)
		other = w.activeShell.Peek()
	}
	if other != current && other != nil {
		w.splitShell.Set(terminalPair{first: current, second: other, across: across})
	}
}
func (w *Window) terminalMenu(m *ui.Menu) {
	tab := w.activeShell.Peek()
	m.Submenu(tr("Choose shell"), func(menu *ui.Menu) {
		names := []string{"bash", "zsh", "fish", "sh", "pwsh"}
		if runtime.GOOS == "windows" {
			names = []string{"pwsh.exe", "powershell.exe", "cmd.exe", "bash.exe"}
		}
		for _, name := range names {
			if exe, err := exec.LookPath(name); err == nil && filepath.IsAbs(exe) {
				menu.Item(name).OnClick(func() { w.startShell(nil, "", exe) })
			}
		}
	})
	if tab == nil {
		return
	}
	m.Item(tr("Rename…")).OnClick(func() {
		w.prompt(tr("Rename…"), "", tab.name.Peek(), tr("Save"), func(value string) { tab.name.Set(value) })
	})
	pair := w.splitShell.Peek()
	m.Item(tr("Split right")).Checked(pair.first != nil && pair.across).OnClick(func() { w.splitTerminal(true) })
	m.Item(tr("Split down")).Checked(pair.first != nil && !pair.across).OnClick(func() { w.splitTerminal(false) })
	m.Separator()
	m.Item(tr("Find")).OnClick(func() { tab.searching.Set(true) })
	selection := tab.term.Selection().Text
	m.Item(tr("Quote")).Disabled(selection == "" || !w.canSubmit()).OnClick(func() { w.quote(tab.name.Peek() + "\n" + selection) })
	m.Item(tr("Copy selection")).Disabled(selection == "").OnClick(func() { w.ui.Clipboard().SetText(selection) })
	m.Item(tr("Paste")).Disabled(tab.exited.Peek()).OnClick(func() { tab.term.Paste(w.ui.Clipboard().Text()) })
	for i, label := range []string{"Larger text", "Smaller text"} {
		m.Item(tr(label)).OnClick(func() {
			if i == 0 {
				tab.font.Size = min(28, tab.font.Size+1)
			} else {
				tab.font.Size = max(9, tab.font.Size-1)
			}
			tab.term.SetFont(tab.font)
		})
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
}
func (w *Window) terminalPane(tab *console) {
	if tab == nil {
		return
	}
	ui.Column().Style(fill, s.MinWidth(0), s.MinHeight(0)).Children(func() {
		ui.Show(tab.exited, func() {
			ui.Row().Style(s.Align(s.Center), s.Padding(4, 10), s.Gap(8)).Children(func() {
				ui.Text(tr("Shell exited")).Style(muted)
				ui.Button(tr("Restart")).OnClick(func() { w.newShell(tab) })
			})
		})
		ui.Show(tab.searching, func() {
			ui.Row().Style(s.Gap(2), s.Padding(3), s.Align(s.Center)).Children(func() {
				ui.SearchField(tab.query).OnChange(func() { tab.term.Search(tab.query.Peek()) }).OnSubmit(tab.term.SearchNext).Style(s.MinWidth(0), s.Grow(1)).Focus()
				ui.Text(func() string { r := tab.matches.Get(); return fmt.Sprintf("%d/%d", r.Selected, r.Total) }).Style(muted)
				ui.Button("↑").Style(flat).OnClick(tab.term.SearchPrevious)
				ui.Button("↓").Style(flat).OnClick(tab.term.SearchNext)
				iconButton(tr("Close"), closeIcon, func() {
					tab.searching.Set(false)
					tab.term.EndSearch()
					tab.query.Set("")
					if tab.view.Valid() {
						tab.view.Focus()
					}
				})
			})
		})
		tab.view = terminal.View(tab.term).Style(fill).OnFocus(func(focused bool) {
			tab.focused = focused
			if focused {
				w.activeShell.Set(tab)
			}
		})
		view := tab.view
		ui.OnCleanup(func() {
			if tab.view == view {
				tab.view = ui.Element{}
				tab.focused = false
			}
		})
		if w.activeShell.Peek() == tab && tab.focusOnMount && !tab.searching.Peek() {
			tab.focusOnMount = false
			// The split may still be collapsed when this branch is built.
			tab.view.AutoFocus()
		}
	})
}
func (w *Window) terminals() {
	for _, next := range []bool{true, false} {
		key := ui.KeyPageDown
		if !next {
			key = ui.KeyPageUp
		}
		ui.Shortcut(ui.Ctrl, key, func() {
			tabs := w.shells.Peek()
			if len(tabs) == 0 {
				return
			}
			i := slices.Index(tabs, w.activeShell.Peek())
			if next {
				i++
			} else {
				i--
			}
			w.selectShell(tabs[(i+len(tabs))%len(tabs)])
		})
	}

	ui.Row().Style(s.Padding(5, 9), s.Gap(4), s.Align(s.Center)).Children(func() {
		ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Overflow(s.ScrollX), s.Gap(4)).Children(func() {
			ui.Dynamic(func() {
				for _, tab := range w.shells.Get() {
					ui.Row().Style(s.NoShrink(true), s.Align(s.Center), s.Radius(7), s.When(func() bool { return w.activeShell.Get() == tab }, s.Background(tint))).Drag(tab).OnDrop(func(moved *console, _ ui.Point) {
						tabs := slices.Clone(w.shells.Peek())
						a, b := slices.Index(tabs, moved), slices.Index(tabs, tab)
						if a < 0 || b < 0 || a == b {
							return
						}
						tabs = slices.Delete(tabs, a, a+1)
						w.shells.Set(slices.Insert(tabs, b, moved))
					}).Children(func() {
						ui.Button(func() string {
							if tab.exited.Get() {
								return "○ " + tab.name.Get()
							}
							switch tab.activity.Get() {
							case terminal.ShellRunning:
								return "● " + tab.name.Get()
							case terminal.ShellIdle:
								return "› " + tab.name.Get()
							}
							return tab.name.Get()
						}).Style(flat, s.FontSize(12)).Label(tab.name).Tooltip(func() string { return strings.TrimSpace(tab.shell + " " + tab.dir) }).OnClick(func() { w.selectShell(tab) }).ContextMenu(func(m *ui.Menu) { w.selectShell(tab); w.terminalMenu(m) })
						iconButton(fmt.Sprintf(tr("Close shell %d"), tab.number), closeIcon, func() { w.removeShell(tab) }).Style(s.Width(20), s.Height(20))
					})
				}
			})
		})
		iconButton(tr("New terminal"), plusIcon, func() { w.newShell(nil) })
		menuIcon(tr("Terminal actions"), moreIcon, w.terminalMenu)
	})
	ui.DynamicOn(w.splitShell.Get, func(p terminalPair) {
		if p.first == nil {
			ui.DynamicOn(w.activeShell.Get, w.terminalPane)
			return
		}
		first, second := func() { w.terminalPane(p.first) }, func() { w.terminalPane(p.second) }
		if p.across {
			ui.SplitPercent(w.shellRatio, first, second).Limits(ui.SplitLimits{FirstMin: 120, SecondMin: 120}).Reset(50).Style(fill)
		} else {
			ui.SplitVerticalPercent(w.shellRatio, first, second).Limits(ui.SplitLimits{FirstMin: 80, SecondMin: 80}).Reset(50).Style(fill)
		}
	})
}

var lightTerminal = &terminal.Theme{
	Background: s.Hex("#ffffff"), Foreground: s.Hex("#0d0d0d"), Selection: s.Hex("#0d0d0d").Alpha(.14),
	Palette: [16]s.Color{s.Hex("#18181b"),
		s.Hex("#b42318"),
		s.Hex("#2e6f52"),
		s.Hex("#8a6732"),
		s.Hex("#1d4ed8"),
		s.Hex("#7e22ce"),
		s.Hex("#0e7490"),
		s.Hex("#e4e4e7"),
		s.Hex("#52525b"),
		s.Hex("#d92d20"),
		s.Hex("#3b8d68"),
		s.Hex("#a17a3d"),
		s.Hex("#2563eb"),
		s.Hex("#9333ea"),
		s.Hex("#0891b2"),
		s.Hex("#f4f4f5")},
}

var darkTerminal = &terminal.Theme{
	Background: s.Hex("#1f2023"), Foreground: s.Hex("#dcdce0"), Selection: s.Hex("#dcdce0").Alpha(.22),
	Palette: [16]s.Color{s.Hex("#2b2d33"),
		s.Hex("#e07b7b"),
		s.Hex("#6fb596"),
		s.Hex("#c8a774"),
		s.Hex("#82aaff"),
		s.Hex("#c792ea"),
		s.Hex("#89ddff"),
		s.Hex("#dcdce0"),
		s.Hex("#686872"),
		s.Hex("#eb9696"),
		s.Hex("#8ecab0"),
		s.Hex("#dcc090"),
		s.Hex("#9ec0ff"),
		s.Hex("#d8b0f0"),
		s.Hex("#a8e7ff"),
		s.Hex("#ececf0")},
}
