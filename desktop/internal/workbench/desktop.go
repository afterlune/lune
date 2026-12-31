package workbench

import (
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"

	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

type desktop struct {
	window       *mygo.Window
	prefs        *ui.Signal[platform.Preferences]
	quick        *ui.Signal[bool]
	sidebarWidth *ui.Signal[float32]
	normal       mygo.Rectangle
	maximized    bool
	shortcut     string
	startupError string
	mounted      bool
}

func newDesktop() desktop {
	p := platform.Defaults()
	return desktop{prefs: ui.NewSignal(p), quick: ui.NewSignal(false), sidebarWidth: ui.NewSignal(p.SidebarWidth)}
}

// Prepare is separate from constructing the view so tests never open a
// user's profile or register a global shortcut.
func (w *Window) Prepare() {
	p, err := platform.LoadPreferences(w.profile)
	if err != nil {
		w.desktop.startupError = err.Error()
	}
	w.desktop.prefs.Set(p)
	w.sidebar.Set(p.Sidebar)
	w.desktop.sidebarWidth.Set(p.SidebarWidth)
	w.width.Set(p.PanelWidth)
	w.unified.Set(p.Unified)
	mygo.Theme.SetSource(mygo.ThemeSource(p.Theme))
	w.remoteProfiles = platform.Profiles{Root: w.profile, Vault: platform.SystemVault{}}
	w.reloadProfiles()
}

func (w *Window) Bind(win *mygo.Window) {
	d := &w.desktop
	d.window = win
	if err := w.register(d.prefs.Peek().Shortcut); err != nil {
		d.startupError = err.Error()
	} else {
		d.shortcut = d.prefs.Peek().Shortcut
	}
	win.OnClose(func(*mygo.CloseEvent) {
		if d.startupError == "" {
			p := w.preferences()
			if p != d.prefs.Peek() {
				_ = p.Save(w.profile)
			}
		}
	})
	win.OnClosed(func() {
		if d.shortcut != "" {
			mygo.GlobalShortcut.Unregister(d.shortcut)
		}
		w.Close()
	})
}

func (w *Window) preferences() platform.Preferences {
	p := w.desktop.prefs.Peek()
	p.Sidebar, p.Unified = w.sidebar.Peek(), w.unified.Peek()
	p.SidebarWidth, p.PanelWidth = w.desktop.sidebarWidth.Peek(), w.width.Peek()
	return p
}

func (w *Window) register(acc string) error {
	d := &w.desktop
	if acc == "" || d.shortcut == acc {
		return nil
	}
	err := mygo.GlobalShortcut.Register(acc, func() {
		if w.ui != nil {
			w.post(w.life, w.toggleQuick)
		}
	})
	if err != nil {
		return errors.New(tr("quick window shortcut unavailable · choose another in Appearance"))
	}
	return nil
}

func (w *Window) applyPreferences(p platform.Preferences) error {
	d := &w.desktop
	old := d.shortcut
	if err := w.register(p.Shortcut); err != nil {
		return err
	}
	if err := p.Save(w.profile); err != nil {
		if old != p.Shortcut && p.Shortcut != "" {
			mygo.GlobalShortcut.Unregister(p.Shortcut)
		}
		return err
	}
	if old != "" && old != p.Shortcut {
		mygo.GlobalShortcut.Unregister(old)
	}
	d.shortcut = p.Shortcut
	d.startupError = ""
	d.prefs.Set(p)
	mygo.Theme.SetSource(mygo.ThemeSource(p.Theme))
	return nil
}

func (w *Window) toggleQuick() {
	d := &w.desktop
	win := d.window
	if win == nil {
		return
	}
	if win.IsMinimized() {
		win.Restore()
	}
	if d.quick.Peek() {
		win.SetAlwaysOnTop(false)
		win.SetMinimumSize(760, 520)
		win.SetBounds(d.normal)
		if d.maximized {
			win.Maximize()
		}
		d.quick.Set(false)
	} else {
		d.normal, d.maximized = win.Bounds(), win.IsMaximized()
		if d.maximized {
			win.Unmaximize()
		}
		w.panel.Set("")
		d.quick.Set(true)
		win.SetMinimumSize(440, 440)
		win.SetSize(680, 600)
		win.Center()
		win.SetAlwaysOnTop(true)
	}
	win.Show()
	win.Focus()
	if w.composerInput != nil && w.composerInput.Valid() {
		w.composerInput.Focus()
	}
}

func (w *Window) appearance() {
	old := w.preferences()
	theme := ui.NewSignal(old.Theme)
	lang := "English"
	if strings.HasPrefix(mygo.App.Locale(), "zh") {
		lang = "简体中文"
	}
	language := ui.NewSignal(lang)
	body, code := ui.NewSignal(strconv.Itoa(old.BodySize)), ui.NewSignal(strconv.Itoa(old.CodeSize))
	steer, details, compact := ui.NewSignal(old.Steer), ui.NewSignal(old.Details), ui.NewSignal(old.CompactUsage)
	binding, _ := ui.ParseKeyShortcut(old.Shortcut)
	shortcut := ui.NewSignal(binding)
	enabled := ui.NewSignal(old.Shortcut != "" && w.desktop.shortcut != "")
	w.show(tr("Appearance"), 520, func() {
		ui.ScrollView().Style(s.MaxHeight(370)).Children(func() {
			ui.Column().Style(s.Gap(10), s.Padding(2)).Children(func() {
				optionRow(tr("Language"), func() { ui.Select(language, []string{"English", "简体中文"}) })
				optionRow(tr("Theme"), func() { ui.Select(theme, []string{"system", "light", "dark"}) })
				optionRow(tr("Text size"), func() { ui.Select(body, []string{"12", "13", "14", "15", "16", "17", "18"}) })
				optionRow(tr("Code size"), func() { ui.Select(code, []string{"10", "11", "12", "13", "14", "15", "16"}) })
				ui.Checkbox(enabled, tr("Use global shortcut"))
				optionRow(tr("Quick window"), func() { ui.ShortcutRecorder(shortcut).Disabled(func() bool { return !enabled.Get() }) })
				ui.Checkbox(steer, tr("Enter steers the running task"))
				ui.Checkbox(details, tr("Expand tool and reasoning details"))
				ui.Checkbox(compact, tr("Compact usage display"))
			})
		})
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr("Save")).OnClick(func() {
				p := w.preferences()
				p.Theme = theme.Peek()
				p.BodySize, _ = strconv.Atoi(body.Peek())
				p.CodeSize, _ = strconv.Atoi(code.Peek())
				p.Steer, p.Details, p.CompactUsage = steer.Peek(), details.Peek(), compact.Peek()
				if !enabled.Peek() {
					p.Shortcut = ""
				} else if binding != shortcut.Peek() {
					p.Shortcut = shortcut.Peek().Accelerator()
				}
				if err := w.applyPreferences(p); err != nil {
					w.task.errorText.Set(err.Error())
					return
				}
				w.dismiss()
				if lang != language.Peek() {
					next := "en"
					if language.Peek() == "简体中文" {
						next = "zh-Hans"
					}
					mygo.App.SetLocale(next)
				}
			})
		})
	})
}

func optionRow(label string, control func()) {
	ui.Row().Style(s.Align(s.Center), s.Gap(14)).Children(func() {
		ui.Text(label).Style(s.Grow(1), ellipsis)
		control()
	})
}

func (w *Window) markdownOptions() *markdown.Options {
	p := w.desktop.prefs.Peek()
	return &markdown.Options{ShareSelection: true, Theme: &markdown.Theme{FontSize: float32(p.BodySize), CodeSize: float32(p.CodeSize) / float32(p.BodySize)}}
}

func (w *Window) screenshot() {
	if w.session == nil {
		return
	}
	ctx := w.session
	capture := func(id int64) {
		w.dismiss()
		go func() {
			data, err := platform.Screenshot(ctx, id)
			w.post(ctx, func() {
				if err != nil {
					w.notice.Set(err.Error())
					return
				}
				w.addFiles([]attachment{{"screenshot.jpg", "image/jpeg", data}})
			})
		}()
	}
	w.show(tr("Attach screenshot"), 470, func() {
		ui.Text(tr("The screenshot is added to this draft for review before sending.")).Style(muted)
		if runtime.GOOS == "linux" {
			ui.Button(tr("Choose with system dialog")).OnClick(func() { capture(0) })
		} else {
			for i, d := range mygo.Screen.Displays() {
				label := d.Label
				if label == "" {
					label = fmt.Sprintf(tr("Display %d"), i+1)
				}
				ui.Button(fmt.Sprintf("%s  ·  %d × %d", label, d.Bounds.Width, d.Bounds.Height)).OnClick(func() { capture(d.ID) })
			}
		}
	})
}

var (
	quickIcon    = shape("M4 4h16v16H4ZM11 11h9v9h-9Z")
	settingsIcon = shape("M3 6h4m4 0h10M7 4h4v4H7ZM3 17h10m4 0h4M13 15h4v4h-4Z")
	cameraIcon   = shape("M3 7h5l2-3h4l2 3h5v13H3ZM8 13a4 4 0 1 0 8 0a4 4 0 1 0-8 0")
)
