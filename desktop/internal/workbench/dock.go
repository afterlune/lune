package workbench

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type pane struct {
	Tabs   []string
	Active string
}
type dockLayout struct {
	Panes           [2]pane
	Across, Visible bool
	Ratio, Width    float32
	Floats          map[string]mygo.Rectangle
}

func (d dockLayout) current() string { return d.Panes[0].Active }
func (d dockLayout) location(id string) int {
	for i, p := range d.Panes {
		if slices.Contains(p.Tabs, id) {
			return i
		}
	}
	return -1
}
func (d *dockLayout) remove(id string) {
	for i := range d.Panes {
		p := &d.Panes[i]
		if j := slices.Index(p.Tabs, id); j >= 0 {
			p.Tabs = slices.Delete(slices.Clone(p.Tabs), j, j+1)
			if p.Active == id {
				p.Active = ""
				if len(p.Tabs) > 0 {
					p.Active = p.Tabs[min(j, len(p.Tabs)-1)]
				}
			}
		}
	}
}
func (d *dockLayout) compact() {
	if len(d.Panes[0].Tabs) == 0 {
		d.Panes[0] = d.Panes[1]
		d.Panes[1] = pane{}
	}
}
func (d *dockLayout) place(id string, side int, before string) {
	if id == "" || before == id {
		return
	}
	d.remove(id)
	p := &d.Panes[side]
	i := slices.Index(p.Tabs, before)
	if i < 0 {
		i = len(p.Tabs)
	}
	p.Tabs = slices.Insert(slices.Clone(p.Tabs), i, id)
	p.Active = id
	d.compact()
}

type spaceTools struct {
	closed     []string
	split      terminalPair
	shellRatio float32
	docs       []*document
	// Session selection and file paths live only for the lifetime of this
	// workspace. Never restore a preview's contents from a previous connection.
	scope, selected string
	file, filter    string
	expanded        map[string]bool
	shells          []*console
	active          *console
	count           int
	floating        map[string]*mygo.Window
}

func (w *Window) toolKey() string {
	if w.target.endpoint != "" {
		return "remote:" + w.target.endpoint
	}
	return w.target.dir
}
func (w *Window) tools() *spaceTools {
	id := w.toolKey()
	if w.studio.spaces[id] == nil {
		w.studio.spaces[id] = &spaceTools{floating: map[string]*mygo.Window{}}
	}
	return w.studio.spaces[id]
}
func (w *Window) parkTools() {
	id := w.toolKey()
	if id == "" {
		return
	}
	t := w.tools()
	if w.draftKey != "" {
		t.docs = w.tree.docs.Peek()
		t.scope, t.selected = w.scope, w.selected.Peek()
		t.file, t.filter = w.tree.file.Peek(), w.tree.filter.Peek()
		t.expanded = maps.Clone(w.tree.expanded)
	}
	t.split, t.shellRatio = w.splitShell.Peek(), w.shellRatio.Peek()
	t.shells, t.active, t.count = w.shells.Peek(), w.activeShell.Peek(), w.termCount
	d := w.studio.dock.Peek()
	d.Width, d.Ratio, d.Visible = w.width.Peek(), w.studio.ratio.Peek(), w.panel.Peek() != ""
	if d.Floats == nil {
		d.Floats = map[string]mygo.Rectangle{}
	}
	for key, f := range t.floating {
		if !f.IsDestroyed() {
			d.Floats[key] = f.Bounds()
			f.Hide()
		}
	}
	w.studio.Layouts[id] = d
	w.saveLayout()
	w.studio.maximized.Set(false)
	w.studio.dock.Set(dockLayout{})
	w.studio.trajectory.Set(false)
	w.studio.trace.reset()
}
func (w *Window) restoreTools() {
	id := w.toolKey()
	t := w.tools()
	w.splitShell.Set(t.split)
	if t.shellRatio <= 0 {
		t.shellRatio = 50
	}
	w.shellRatio.Set(t.shellRatio)
	w.shells.Set(t.shells)
	w.activeShell.Set(t.active)
	w.termCount = t.count
	// Transfer ownership back to the visible workspace. A closed tab
	// must not stay alive through a second copy of the previous split.
	t.shells, t.active, t.split = nil, nil, terminalPair{}
	d := w.studio.Layouts[id]
	if d.Ratio < 10 || d.Ratio > 90 {
		d.Ratio = 50
	}
	w.studio.ratio.Set(d.Ratio)
	if d.Width > 0 {
		w.width.Set(d.Width)
	} else {
		w.width.Set(w.desktop.prefs.Peek().PanelWidth)
	}
	w.studio.dock.Set(d)
	if d.Visible {
		w.panel.Set(d.current())
	}
}
func (w *Window) releaseTools(id string) {
	t := w.studio.spaces[id]
	if t == nil {
		return
	}
	delete(w.studio.spaces, id)
	if t.scope != "" {
		prefix := t.scope + "\x00"
		maps.DeleteFunc(w.reading.saved, func(key string, _ position) bool { return strings.HasPrefix(key, prefix) })
		maps.DeleteFunc(w.studio.folds, func(key string, _ *ui.Signal[bool]) bool { return strings.HasPrefix(key, prefix) })
	}
	for _, win := range t.floating {
		win.Destroy()
	}
	for _, shell := range t.shells {
		shell.term.Close()
	}
}
func (w *Window) panelVisible(id string) bool {
	if w.panel.Peek() == id {
		return true
	}
	if t := w.studio.spaces[w.toolKey()]; t != nil && t.floating[id] != nil {
		return true
	}
	return w.panel.Peek() != "" && w.studio.dock.Peek().Panes[1].Active == id
}
func (w *Window) activateTab(id string) {
	if f := w.tools().floating[id]; f != nil {
		f.Show()
		f.Focus()
		return
	}
	d := w.studio.dock.Peek()
	if side := d.location(id); side < 0 {
		d.place(id, 0, "")
	} else {
		d.Panes[side].Active = id
	}
	w.applyDock(d)
}
func (w *Window) applyDock(d dockLayout) {
	d.compact()
	w.studio.dock.Set(d)
	w.panel.Set(d.current())
	if d.current() == "" {
		w.studio.maximized.Set(false)
	}
}
func (w *Window) removeTab(id string) {
	d := w.studio.dock.Peek()
	d.remove(id)
	w.applyDock(d)
}
func (w *Window) moveTab(id string, side int, before string) {
	if id == before {
		return
	}
	t := w.tools()
	if f := t.floating[id]; f != nil {
		delete(t.floating, id)
		f.Destroy()
	}
	d := w.studio.dock.Peek()
	d.place(id, side, before)
	w.applyDock(d)
}
func (w *Window) restoreFloats() {
	t := w.tools()
	layout := w.studio.dock.Peek()
	// Only a workspace transition restores detached windows. Reconnecting a
	// peer must not resurrect a tab the user has since docked or closed.
	if len(layout.Floats) == 0 {
		return
	}
	floats := layout.Floats
	layout.Floats = nil
	w.studio.dock.Set(layout)
	for id, bounds := range floats {
		if f := t.floating[id]; f != nil {
			fitWindow(f, 340, 260)
			f.ShowInactive()
			continue
		}
		if !slices.ContainsFunc(panelTabs(), func(tab panelTab) bool { return tab.id == id }) {
			continue
		}
		if id == "terminal" && w.remote.Peek() {
			continue
		}
		w.floatTab(id, bounds)
	}
}
func fitBounds(b, area mygo.Rectangle, minW, minH int) mygo.Rectangle {
	if area.Width <= 0 || area.Height <= 0 {
		return b
	}
	b.Width = min(area.Width, max(minW, b.Width))
	b.Height = min(area.Height, max(minH, b.Height))
	b.X = min(max(area.X, b.X), area.X+area.Width-b.Width)
	b.Y = min(max(area.Y, b.Y), area.Y+area.Height-b.Height)
	return b
}
func fitWindow(win *mygo.Window, minW, minH int) {
	if win == nil || win.IsDestroyed() || win.IsFullScreen() || win.IsMinimized() || win.IsMaximized() {
		return
	}
	old := win.Bounds()
	if next := fitBounds(old, mygo.Screen.DisplayMatching(old).WorkArea, minW, minH); next != old {
		win.SetBounds(next)
	}
}
func (w *Window) fitDisplays() {
	if w.desktop.quick.Peek() {
		fitWindow(w.desktop.window, 440, 440)
	} else {
		fitWindow(w.desktop.window, 980, 680)
	}
	if active := w.studio.spaces[w.toolKey()]; active != nil {
		for _, win := range active.floating {
			fitWindow(win, 340, 260)
		}
	}
}
func (w *Window) dockFloating(key, id string, source *mygo.Window, side int) {
	w.post(w.life, func() {
		if source == nil || w.toolKey() != key || w.tools().floating[id] != source {
			return
		}
		w.moveTab(id, side, "")
		if win := w.desktop.window; win != nil {
			win.Show()
			win.Focus()
		}
	})
}

func (w *Window) floatTab(id string, b mygo.Rectangle) {
	if w.desktop.window == nil {
		return
	}
	t := w.tools()
	if t.floating[id] != nil {
		return
	}
	key := w.toolKey()
	label := id
	for _, tab := range panelTabs() {
		if tab.id == id {
			label = tr(tab.label)
		}
	}
	if b.Width == 0 {
		p := mygo.Screen.CursorScreenPoint()
		b = mygo.Rectangle{X: p.X - 150, Y: p.Y - 20, Width: 660, Height: 520}
	}
	area := mygo.Screen.DisplayMatching(b).WorkArea
	b = fitBounds(b, area, 340, 260)
	if w.studio.dock.Peek().location(id) >= 0 {
		w.removeTab(id)
	}
	var win *mygo.Window
	win = mygo.NewWindow(mygo.WindowOptions{TitleBarStyle: mygo.TitleBarHidden, HideWindowButtons: true, TitleBarHeight: 34, Title: label + " · " + filepath.Base(w.target.label()) + " · Lune", X: b.X, Y: b.Y, Width: b.Width, Height: b.Height, MinWidth: 340, MinHeight: 260, Content: ui.View(func() {
		ui.Current().SetThemes(windowTheme(ui.LightTheme()), windowTheme(ui.DarkTheme()))
		ui.Current().SetMenuPresentation(ui.PopoverMenus)
		ui.DynamicOn(func() string { return w.desktop.prefs.Get().Bindings }, func(raw string) {
			shortcut := w.keyMap(raw)["Float or dock panel"]
			if !shortcut.IsZero() {
				ui.Shortcut(shortcut.Mods, shortcut.Key, func() { w.dockFloating(key, id, win, 0) })
			}
		})
		ui.Column().Style(s.Background(canvas), s.TextColor(ink), s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			w.titleBar(func() *mygo.Window { return win }, label, false)
			ui.Show(func() bool { _ = w.dir.Get(); return w.toolKey() == key }, func() {
				ui.Row().Style(s.Align(s.Center), s.Padding(5, 10), s.Background(side), s.Gap(8)).Children(func() {
					ui.Button(label).Style(flat, s.Grow(1), s.Justify(s.Start)).Drag(id).OnDragMissed(func(at ui.Point) {
						f := t.floating[id]
						if f == nil {
							return
						}
						src := f.ContentBounds()
						if at.X >= 0 && at.X < float32(src.Width) && at.Y >= 0 && at.Y < float32(src.Height) {
							return
						}
						// Window-relative coordinates use the source DPI. Let
						// the OS map the cursor on the destination monitor.
						cursor := mygo.Screen.CursorScreenPoint()
						main := w.desktop.window.ContentBounds()
						if cursor.X < main.X || cursor.Y < main.Y || cursor.X >= main.X+main.Width || cursor.Y >= main.Y+main.Height {
							return
						}
						side := 0
						if pane := w.studio.paneViews[1]; pane.Valid() {
							b := pane.Bounds()
							x, y := float32(cursor.X-main.X), float32(cursor.Y-main.Y)
							if x >= b.X && x < b.X+b.W && y >= b.Y && y < b.Y+b.H {
								side = 1
							}
						}
						w.dockFloating(key, id, f, side)
					})
					iconButton(tr("Dock"), sidebarIcon, func() { w.dockFloating(key, id, win, 0) })
				})
				w.panelBody(id)
			})
		})
	})})
	t.floating[id] = win
	win.OnClosed(func() {
		if t.floating[id] != win {
			return
		}
		delete(t.floating, id)
		w.post(w.life, func() {
			if w.toolKey() == key && w.studio.spaces[key] == t {
				w.moveTab(id, 0, "")
			}
		})
	})
}
func (w *Window) inspector() {
	ui.Column().Style(fill, s.Background(canvas), s.BorderWidth(0, 0, 0, 1), s.BorderColor(line)).Children(func() {
		ui.Dynamic(func() {
			d := w.studio.dock.Get()
			if d.current() == "" {
				d.place(w.panel.Get(), 0, "")
			}
			first := func() { w.renderPane(0, d.Panes[0]) }
			if d.Panes[1].Active == "" {
				first()
				return
			}
			second := func() { w.renderPane(1, d.Panes[1]) }
			if d.Across {
				ui.SplitPercent(w.studio.ratio, first, second).Limits(ui.SplitLimits{FirstMin: 170, SecondMin: 170}).Reset(50).Style(fill)
			} else {
				ui.SplitVerticalPercent(w.studio.ratio, first, second).Limits(ui.SplitLimits{FirstMin: 145, SecondMin: 145}).Reset(50).Style(fill)
			}
		})
	})
}

type dockDrag struct{ id string }

func (w *Window) renderPane(side int, p pane) {
	paneView := ui.Column().Style(fill, s.MinWidth(0), s.MinHeight(0))
	w.studio.paneViews[side] = paneView
	ui.OnCleanup(func() {
		if w.studio.paneViews[side] == paneView {
			w.studio.paneViews[side] = ui.Element{}
		}
	})
	paneView.Children(func() {
		ui.Row().Style(s.Height(40), s.Align(s.Center), s.Padding(0, 5), s.Background(subtle), s.BorderWidth(0, 0, .5, 0), s.BorderColor(line)).OnDrop(func(d dockDrag, _ ui.Point) { w.moveTab(d.id, side, "") }).Children(func() {
			ui.Row().Style(fill, s.Overflow(s.ScrollX)).Children(func() {
				for _, id := range p.Tabs {
					label := id
					for _, t := range w.tabs() {
						if t.id == id {
							label = tr(t.label)
						}
					}
					over := ui.NewSignal(false)
					ui.Button(label).Label(label).Style(flat, s.NoShrink(true), s.Height(33), s.When(over.Get, s.BorderWidth(0, 0, 0, 2), s.BorderColor(accent)), s.FontSize(12), s.When(p.Active == id, s.Background(canvas), s.TextColor(accent))).OnClick(func() { w.openPanel(id) }).ContextMenu(func(m *ui.Menu) { w.tabMenu(m, p, id, side) }).Drag(dockDrag{id}).OnDragOver(func(d dockDrag, enter bool) { over.Set(enter && d.id != id) }).OnDrop(func(d dockDrag, _ ui.Point) { w.moveTab(d.id, side, id) }).OnDragMissed(func(at ui.Point) {
						if w.desktop.window == nil {
							return
						}
						key := w.toolKey()
						b := w.desktop.window.ContentBounds()
						if at.X < 0 || at.Y < 0 || at.X > float32(b.Width) || at.Y > float32(b.Height) {
							w.post(w.life, func() {
								if key == w.toolKey() {
									w.floatTab(id, mygo.Rectangle{})
								}
							})
						}
					})
				}
			})
			menuIcon(tr("Panels"), plusIcon, w.panelMenu).Style(s.Width(25))
			menuIcon(tr("Tab actions"), moreIcon, func(m *ui.Menu) { w.tabMenu(m, p, p.Active, side) }).Style(s.Width(25))
			iconButton(tr("Hide panel"), closeIcon, func() { w.studio.maximized.Set(false); w.panel.Set("") }).Style(s.Width(25))
		})
		hint := ui.NewSignal("")
		target := ui.Column().Style(fill, s.BorderColor(accent),
			s.When(func() bool { return hint.Get() == "right" }, s.BorderWidth(0, 4, 0, 0)),
			s.When(func() bool { return hint.Get() == "bottom" }, s.BorderWidth(0, 0, 4, 0)),
			s.When(func() bool { return hint.Get() == "here" }, s.BorderWidth(2)))
		destination := func(at ui.Point) string {
			b := target.Bounds()
			if w.studio.dock.Peek().Panes[1].Active == "" && len(p.Tabs) > 1 {
				if at.X > b.W*.75 {
					return "right"
				}
				if at.Y > b.H*.75 {
					return "bottom"
				}
			}
			return "here"
		}
		target.OnDragOver(func(_ dockDrag, over bool) {
			if !over {
				hint.Set("")
			}
		}).OnDragMove(func(_ dockDrag, at ui.Point) { hint.Set(destination(at)) }).OnDrop(func(item dockDrag, at ui.Point) {
			hint.Set("")
			if sideName := destination(at); sideName != "here" {
				d := w.studio.dock.Peek()
				d.Across = sideName == "right"
				d.place(item.id, 1, "")
				w.applyDock(d)
			} else {
				w.moveTab(item.id, side, "")
			}
		}).Children(func() { w.panelBody(p.Active) })
	})
}
func (w *Window) focusedPane() int {
	if pane := w.studio.paneViews[1]; pane.Valid() && pane.FocusWithin() {
		return 1
	}
	return 0
}
func (w *Window) cyclePanel(delta int) {
	if w.panel.Peek() == "" || w.desktop.quick.Peek() {
		return
	}
	p := w.studio.dock.Peek().Panes[w.focusedPane()]
	index := slices.Index(p.Tabs, p.Active)
	if index < 0 {
		return
	}
	visible := w.tabs()
	for i := 1; i < len(p.Tabs); i++ {
		id := p.Tabs[(index+delta*i+len(p.Tabs))%len(p.Tabs)]
		if slices.ContainsFunc(visible, func(t panelTab) bool { return t.id == id }) {
			w.openPanel(id)
			return
		}
	}
}
func (w *Window) tabMenu(m *ui.Menu, p pane, id string, side int) {
	i := slices.Index(p.Tabs, id)
	if i > 0 {
		m.Item(tr("Move left")).OnClick(func() { w.moveTab(id, side, p.Tabs[i-1]) })
	}
	if i >= 0 && i+1 < len(p.Tabs) {
		m.Item(tr("Move right")).OnClick(func() {
			before := ""
			if i+2 < len(p.Tabs) {
				before = p.Tabs[i+2]
			}
			w.moveTab(id, side, before)
		})
	}
	m.Item(tr("Float window")).OnClick(func() { w.floatTab(id, mygo.Rectangle{}) })
	m.Item(tr("Maximize panel")).Checked(w.studio.maximized.Peek()).OnClick(func() { w.studio.maximized.Set(!w.studio.maximized.Peek()) })
	for i, label := range []string{"Split down", "Split right"} {
		m.Item(tr(label)).Disabled(len(p.Tabs) < 2 && w.studio.dock.Peek().Panes[1].Active == "").OnClick(func() {
			d := w.studio.dock.Peek()
			d.Across = i == 1
			d.place(id, 1-side, "")
			w.applyDock(d)
		})
	}
	m.Separator()
	for i, label := range []string{"Close tab", "Close others", "Close tabs to right"} {
		m.Item(tr(label)).OnClick(func() {
			d := w.studio.dock.Peek()
			for j, key := range p.Tabs {
				if i == 0 && key == id || i == 1 && key != id || i == 2 && j > slices.Index(p.Tabs, id) {
					d.remove(key)
				}
			}
			if before := w.studio.dock.Peek(); before.location("files") >= 0 && d.location("files") < 0 {
				w.beforeCloseDocs(w.tree.docs.Peek(), func() {
					w.tree.docs.Set(nil)
					w.tree.show(nil)
					w.watchFolders()
					w.backupEditors()
					w.applyDock(d)
				})
				return
			}
			w.applyDock(d)
		})
	}
}
