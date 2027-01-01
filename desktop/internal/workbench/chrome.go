package workbench

import (
	"encoding/json"
	"fmt"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var (
	minimizeIcon    = shape("M4 12h16")
	maximizeIcon    = shape("M5 5h14v14H5z")
	commandKeysIcon = shape("M8 8H6a3 3 0 1 1 3-3v14a3 3 0 1 1-3-3h12a3 3 0 1 1-3 3V5a3 3 0 1 1 3 3H8")
)

func (w *Window) titleBar(window func() *mygo.Window, label string, main bool) {
	ui.Row().DragWindow().Style(s.NoShrink(true), s.Height(34), s.Align(s.Center), s.Background(side), s.Padding(0, 0, 0, 14), s.BorderWidth(0, 0, .5, 0), s.BorderColor(hairline), s.Gap(4)).Children(func() {
		ui.Icon(moonIcon).Style(s.Width(15), s.Height(15), s.TextColor(accent))
		ui.Text("Lune").Style(strong, s.FontSize(12))
		if main {
			ui.Text(func() string {
				if w.private == nil {
					return tr("Secure storage unavailable · drafts and automations disabled")
				}
				if dir := w.workspaceName(); dir != "" {
					return " / " + dir
				}
				return ""
			}).Style(muted, ellipsis, s.Grow(1), s.Margin(0, 6))
			ui.Button(func() string {
				active := w.updates.count.Get()
				if active == 0 {
					return tr("Task center")
				}
				return fmt.Sprintf(tr("%d active"), active)
			}).Tooltip(tr("Task center")).Style(flat, muted, s.Height(26), s.Padding(0, 8), s.When(func() bool { return w.updates.count.Get() > 0 }, s.Background(tint), s.TextColor(accent))).OnClick(w.taskCenter)
			iconButton(tr("Automations"), clockIcon, w.automations).Style(s.Width(27), s.Height(26))
		} else {
			ui.Text(label).Style(muted, ellipsis, s.Grow(1))
		}
		ui.Box().Style(s.Width(1), s.Height(14), s.Margin(0, 4), s.Background(line))
		control := func(title string, icon *ui.SVG, run func(*mygo.Window)) {
			iconButton(tr(title), icon, func() {
				if win := window(); win != nil {
					run(win)
				}
			}).Style(s.Radius(0), s.Width(39), s.Height(34), s.TextColor(secondary), s.When(title == "Close", s.Hover(s.Background(danger), s.TextColor(s.Hex("#ffffff")))))
		}
		control("Minimize", minimizeIcon, (*mygo.Window).Minimize)
		control("Maximize / restore", maximizeIcon, func(win *mygo.Window) {
			if win.IsMaximized() {
				win.Unmaximize()
			} else {
				win.Maximize()
			}
		})
		control("Close", closeIcon, (*mygo.Window).Close)
	})
}

type binding struct {
	title string
	mods  ui.Modifiers
	key   ui.Key
	run   func()
}

func (w *Window) commandsForKeys() []binding {
	return []binding{
		{"Sessions", ui.Cmd, ui.KeyB, w.toggleSidebar},
		{"Commands", ui.Cmd, ui.KeyK, w.palette},
		{"Quick open", ui.Cmd, ui.KeyP, func() { w.searchWorkspace(false) }},
		{"Search workspace", ui.Cmd | ui.Shift, ui.KeyF, func() { w.searchWorkspace(true) }},
		{"New session", ui.Cmd, ui.KeyN, w.newSession},
		{"Trajectory", ui.Cmd | ui.Shift, ui.KeyT, func() {
			if w.desktop.quick.Peek() || w.selected.Peek() == "" {
				return
			}
			if w.studio.trajectory.Peek() {
				w.showChat("")
			} else {
				w.showTrace("")
			}
		}},
		{"Message", ui.Cmd | ui.Shift, ui.KeyM, func() {
			if w.composerInput != nil && w.composerInput.Valid() {
				w.composerInput.Focus()
			}
		}},
		{"Open workspace", ui.Cmd, ui.KeyO, w.choose},
		{"Git", ui.Cmd | ui.Shift, ui.KeyG, func() {
			if w.peer.Workspace() != nil {
				w.openPanel("git")
			}
		}},
		{"Terminal", ui.Cmd, ui.KeyBackquote, func() {
			if w.target.dir != "" {
				w.toggle("terminal")
			}
		}},
		{"Previous panel", ui.Cmd | ui.Shift, ui.KeyBracketLeft, func() { w.cyclePanel(-1) }},
		{"Next panel", ui.Cmd | ui.Shift, ui.KeyBracketRight, func() { w.cyclePanel(1) }},
		{"Float or dock panel", ui.Cmd | ui.Shift, ui.KeyF6, func() {
			if w.panel.Peek() != "" && !w.desktop.quick.Peek() {
				if id := w.studio.dock.Peek().Panes[w.focusedPane()].Active; id != "" {
					w.floatTab(id, mygo.Rectangle{})
				}
			}
		}},
		{"Task center", ui.Cmd | ui.Shift, ui.KeyJ, w.taskCenter},
		{"Automations", ui.Cmd | ui.Shift, ui.KeyA, w.automations},
	}
}
func (w *Window) keyMap(raw string) map[string]ui.KeyShortcut {
	var overrides map[string]string
	_ = json.Unmarshal([]byte(raw), &overrides)
	keys := map[string]ui.KeyShortcut{}
	for _, item := range w.commandsForKeys() {
		key := ui.KeyShortcut{Mods: item.mods, Key: item.key}
		if a, ok := overrides[item.title]; ok {
			if v, err := ui.ParseKeyShortcut(a); err == nil {
				key = v
			}
		}
		keys[item.title] = key
	}
	return keys
}
func (w *Window) bindCommands() {
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyP, w.palette)
	ui.DynamicOn(func() string { return w.desktop.prefs.Get().Bindings }, func(raw string) {
		keys := w.keyMap(raw)
		for _, b := range w.commandsForKeys() {
			k := keys[b.title]
			if k.IsZero() {
				continue
			}
			ui.Shortcut(k.Mods, k.Key, func() {
				if w.dialog.Peek() == nil {
					b.run()
				}
			})
		}
	})
}
func (d *configEditor) shortcuts() {
	w := d.w
	current := w.keyMap(w.desktop.prefs.Peek().Bindings)
	values := map[string]*ui.Signal[ui.KeyShortcut]{}
	for title, k := range current {
		values[title] = ui.NewSignal(k)
	}
	d.showSection("Keyboard shortcuts", func() {
		for _, b := range w.commandsForKeys() {
			optionRow(tr(b.title), func() { ui.ShortcutRecorder(values[b.title]).Label(tr(b.title)) })
		}
		ui.Row().Style(s.Gap(6), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Defaults")).OnClick(func() {
				for name, key := range w.keyMap("") {
					values[name].Set(key)
				}
			})
			ui.PrimaryButton(tr("Save")).OnClick(func() {
				p := w.preferences()
				shortcuts := map[string]string{}
				used := map[ui.KeyShortcut]bool{{Mods: ui.Cmd | ui.Shift, Key: ui.KeyP}: true, {Mods: ui.Cmd, Key: ui.KeyS}: true, {Mods: ui.Cmd, Key: ui.KeyW}: true, {Mods: ui.Cmd, Key: ui.KeyF}: true}
				for id, value := range values {
					k := value.Peek()
					if !k.IsZero() && (used[k] || k.Accelerator() == p.Shortcut || k.Mods == 0) {
						w.task.errorText.Set(tr("Duplicate or reserved shortcut"))
						return
					}
					used[k] = true
					shortcuts[id] = k.Accelerator()
				}
				data, err := json.Marshal(shortcuts)
				if err != nil {
					return
				}
				p.Bindings = string(data)
				if err = w.applyPreferences(p); err != nil {
					w.task.errorText.Set(err.Error())
					return
				}
				w.dismiss()
			})
		})
	})
}
