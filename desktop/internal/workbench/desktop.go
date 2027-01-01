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
)

type desktop struct {
	native       bool
	window       *mygo.Window
	prefs        *ui.Signal[platform.Preferences]
	quick        *ui.Signal[bool]
	sidebarWidth *ui.Signal[float32]
	normal       mygo.Rectangle
	maximized    bool
	shortcut     string
	startupError string
	mounted      bool
	hidden       *ui.Signal[bool]
}

func newDesktop() desktop {
	p := platform.Defaults()
	return desktop{hidden: ui.NewSignal(false), prefs: ui.NewSignal(p), quick: ui.NewSignal(false), sidebarWidth: ui.NewSignal(p.SidebarWidth)}
}

// Prepare is separate from constructing the view so tests never open a
// user's profile or register a global shortcut.
func (w *Window) Prepare() {
	w.desktop.native = true
	w.loadLayout()
	store, openErr := platform.OpenPrivate(w.profile)
	if openErr != nil {
		w.desktop.startupError = tr("Secure storage unavailable · drafts and automations disabled")
	} else {
		w.usePrivate(store)
	}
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
	unwatch := mygo.Screen.OnDisplaysChanged(func() {
		if w.ui != nil {
			w.post(w.life, w.fitDisplays)
		}
	})
	win.OnHide(func() { d.hidden.Set(true) })
	win.OnMinimize(func() { d.hidden.Set(true) })
	win.OnShow(w.workspaceShown)
	win.OnRestore(w.workspaceShown)
	if err := w.register(d.prefs.Peek().Shortcut); err != nil {
		d.startupError = err.Error()
	} else {
		d.shortcut = d.prefs.Peek().Shortcut
	}
	approved := false
	win.OnClose(func(event *mygo.CloseEvent) {
		if w.publishing.Peek() {
			event.PreventDefault()
			return
		}
		if !approved {
			docs := w.allDocuments()
			if hasModified(docs) {
				event.PreventDefault()
				w.beforeCloseDocs(docs, func() {
					for _, d := range docs {
						d.discarding = true
					}
					approved = true
					win.Close()
				})
				return
			}
		}
		if !w.flushRecovery() {
			event.PreventDefault()
			approved = false
			for _, doc := range w.allDocuments() {
				doc.discarding = false
			}
			w.notice.Set(tr("Cannot save or read private recovery data"))
			return
		}
		if d.startupError == "" {
			p := w.preferences()
			if p != d.prefs.Peek() {
				_ = p.Save(w.profile)
			}
		}
	})
	w.startServices()
	win.OnFocus(func() { w.markRead() })
	win.OnClosed(func() {
		unwatch()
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
		win.SetMinimumSize(980, 680)
		win.SetBounds(fitBounds(d.normal, mygo.Screen.DisplayMatching(d.normal).WorkArea, 980, 680))
		if d.maximized {
			win.Maximize()
		}
		d.quick.Set(false)
	} else {
		d.normal, d.maximized = win.Bounds(), win.IsMaximized()
		if d.maximized {
			win.Unmaximize()
		}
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

func (w *Window) appearance() { w.show(tr("Appearance"), 520, w.appearanceBody()) }
func (w *Window) appearanceBody() func() {
	old := w.preferences()
	theme := ui.NewSignal(old.Theme)
	notifications := ui.NewSignal(!old.MuteNotifications)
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
	return func() {
		section := func(label string, controls func()) {
			ui.Text(label).Style(muted, strong)
			ui.Column().Style(s.Background(subtle), s.BorderWidth(.5), s.BorderColor(hairline), s.Radius(14), s.Padding(12, 15), s.Gap(10)).Children(controls)
		}
		ui.ScrollView().Style(s.MaxHeight(func() float32 { return min(480, max(180, w.size.Get().Height-296)) })).Children(func() {
			ui.Column().Style(s.Gap(12), s.Padding(1)).Children(func() {
				ui.Text(tr("Configure personal appearance, typography, and interaction preferences.")).Style(muted)
				section(tr("Appearance & language"), func() {
					optionRow(tr("Appearance"), func() {
						ui.Button(func() string { return themeName(theme.Get()) }).Menu(func(m *ui.Menu) {
							for _, option := range []string{"system", "light", "dark"} {
								m.Item(themeName(option)).Checked(theme.Peek() == option).OnClick(func() { theme.Set(option) })
							}
						}).Style(s.Width(174))
					})
					ui.Divider()
					optionRow(tr("Interface language"), func() { ui.Select(language, []string{"English", "简体中文"}).Style(s.Width(174)) })
				})
				section(tr("Typography & display"), func() {
					optionRow(tr("Message text size"), func() { ui.Select(body, []string{"12", "13", "14", "15", "16", "17", "18"}).Style(s.Width(174)) })
					ui.Divider()
					optionRow(tr("Code text size"), func() { ui.Select(code, []string{"10", "11", "12", "13", "14", "15", "16"}).Style(s.Width(174)) })
					ui.Divider()
					ui.Checkbox(compact, tr("Compact usage display"))
				})
				section(tr("Behavior"), func() {
					ui.Checkbox(notifications, tr("Desktop task notifications"))
					ui.Checkbox(steer, tr("Enter steers the running task"))
					ui.Checkbox(details, tr("Expand tool and reasoning details"))
					ui.Checkbox(enabled, tr("Use global shortcut"))
					optionRow(tr("Quick window"), func() { ui.ShortcutRecorder(shortcut).Disabled(func() bool { return !enabled.Get() }) })
				})
			})
		})
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr("Save")).OnClick(func() {
				p := w.preferences()
				p.Theme = theme.Peek()
				p.MuteNotifications = !notifications.Peek()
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
	}
}

func optionRow(label string, control func()) {
	ui.Row().Style(s.Align(s.Center), s.Gap(14)).Children(func() {
		ui.Text(label).Style(s.Grow(1), ellipsis)
		control()
	})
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

var settingsIcon = shape("M3 6h4m4 0h10M7 4h4v4H7ZM3 17h10m4 0h4M13 15h4v4h-4Z")
