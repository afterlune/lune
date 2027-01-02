package workbench

import (
	"github.com/egoist/mygo"
	"path/filepath"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var (
	fill     = s.Of(s.Grow(1), s.MinWidth(0), s.MinHeight(0))
	ellipsis = s.Of(s.NoWrap(true), s.MaxLines(1), s.Ellipsis("…"), s.MinWidth(0))
)

var (
	shieldIcon = shape("M12 3l8 3v6q0 6-8 9-8-3-8-9V6Z")
	effortIcon = shape("M4 17v3m5-7v7m5-11v11m5-16v16")
	rightIcon  = shape("M9 6l6 6-6 6")
	panelIcon  = shape("M5 4h14q2 0 2 2v12q0 2-2 2H5q-2 0-2-2V6q0-2 2-2ZM15 4v16")
	remoteIcon = shape("M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0M3 12h18M12 3q-8 9 0 18q8-9 0-18")
	downIcon   = shape("M6 9l6 6 6-6")
	sendIcon   = shape("M12 20V4m-7 7 7-7 7 7")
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
	return ui.Button("").Label(name).Tooltip(name).OnClick(click).Style(flat, s.Width(32), s.Height(32), s.Padding(0), s.Align(s.Center), s.Justify(s.Center)).Children(func() {
		ui.Icon(icon).Style(s.Width(16), s.Height(16))
	})
}

func (w *Window) View() {
	if w.ui == nil {
		if w.StartupTiming != nil {
			w.StartupTiming("view_start")
		}
		w.ui = ui.Current()
		w.ui.SetThemes(windowTheme(ui.LightTheme()), windowTheme(ui.DarkTheme()))
		// Start connecting before the first layout. An explicit workspace
		// never needs the home screen or its initial frame.
		if w.initial != "" && w.life.Err() == nil {
			w.open(w.initial)
		}
	}
	w.ui.SetMenuPresentation(ui.PopoverMenus)
	w.bindCommands()
	root := ui.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(canvas), s.TextColor(ink), s.FontSize(14))
	w.size = root.Size()
	root.Children(func() {
		if w.desktop.native {
			w.titleBar(func() *mygo.Window { return w.desktop.window }, "", true)
		}
		ui.Show(func() bool { return !w.desktop.quick.Get() && w.studio.maximized.Get() }, w.inspector, func() {
			ui.Row().Style(fill, s.Align(s.Stretch)).Children(func() {
				ui.Show(func() bool { return !w.desktop.quick.Get() && (!w.sidebar.Get() || w.hideSidebar()) }, w.rail)
				ui.Split(w.desktop.sidebarWidth, w.navigation, func() {
					ui.Show(func() bool { return w.dir.Get() == "" && w.view.Get() == nil && w.panel.Get() == "" }, w.home, func() {
						hidden := func() bool { return w.desktop.quick.Get() || w.panel.Get() == "" }
						// Split builds both panes even when collapsed. Mount tools on
						// first use, then let Split retain their scroll and IME state.
						ui.Split(w.width, w.conversation, func() {
							mounted := false
							ui.Show(func() bool { return mounted || !hidden() }, func() {
								mounted = true
								w.inspector()
							})
						}).Second().Collapsed(hidden).
							LimitsFunc(func(room float32) ui.SplitLimits {
								return ui.SplitLimits{FirstMin: 400, SecondMin: 300, SecondMax: max(300, min(room-400, w.size.Get().Width*.70))}
							}).Reset(648).Style(fill)
					})
				}).Limits(ui.SplitLimits{FirstMin: 264, FirstMax: 420, SecondMin: 400}).Reset(280).
					Collapsed(func() bool { return w.desktop.quick.Get() || !w.sidebar.Get() || w.hideSidebar() }).Style(fill)
			})
		})
	})
	w.dialogs()
	if w.desktop.mounted {
		return
	}
	w.desktop.mounted = true
	if report := w.StartupTiming; report != nil {
		report("view_built")
		first, ready, typed, measured := true, false, false, false
		ui.AfterFrame(func() {
			if measured {
				return
			}
			if first {
				report("first_frame")
				first = false
			}
			if w.composerInput == nil || !w.composerInput.Valid() {
				return
			}
			if !ready {
				if w.canSubmit() && w.draftKey != "" {
					ready = true
					w.firstInput = func() {
						typed = true
						report("input_changed")
					}
					report("composer_ready")
				}
			} else if typed {
				measured = true
				report("input_frame")
			}
		})
	}
	w.startRecovery()
	w.startServices()
	w.ui.Post(func() {
		if w.desktop.startupError != "" {
			w.notice.Set(w.desktop.startupError)
		}
	})
	if w.initial == "" {
		w.loadSpaces(true)
	}
}

func (w *Window) hideSidebar() bool {
	return w.size.Get().Width < 1024 && !w.studio.narrow.Get() || w.panel.Get() != "" && w.size.Get().Width < w.desktop.sidebarWidth.Get()+700
}
func (w *Window) toggleSidebar() {
	if w.desktop.quick.Peek() {
		w.toggleQuick()
		return
	}
	if w.size.Peek().Width < 1024 {
		w.studio.narrow.Set(!w.studio.narrow.Peek())
		w.sidebar.Set(w.studio.narrow.Peek())
		if w.sidebar.Peek() {
			w.panel.Set("")
		}
		return
	}
	if w.hideSidebar() {
		w.panel.Set("")
		w.sidebar.Set(true)
		return
	}
	w.sidebar.Set(!w.sidebar.Peek())
}

func (w *Window) workspaceName() string {
	if w.remote.Get() {
		if name := w.tree.info.Get().Name; name != "" && name != w.dir.Get() {
			return w.dir.Get() + " / " + name
		}
		return w.dir.Get()
	}
	if w.dir.Get() == "" {
		return ""
	}
	return w.projectLabel(w.dir.Get(), filepath.Base(w.dir.Get()))
}

func (w *Window) conversation() {
	ui.Column().Style(fill).Children(func() {
		ui.Row().Style(bar, s.TextColor(secondary), s.Height(42), s.Padding(4, 16, 0, 20)).Children(func() {
			ui.Show(w.desktop.quick, func() { iconButton(tr("Sessions"), sidebarIcon, w.toggleSidebar) })
			ui.Button("").Label(tr("Switch workspace")).Menu(w.workspaceMenu).Style(flat, s.Padding(4, 1), s.MaxWidth(170), s.MinWidth(0)).Children(func() {
				ui.Text(w.workspaceName).Style(ellipsis, s.FontSize(13)).Tooltip(w.dir)
			})
			ui.Text("/").Style(s.TextColor(faint))
			ui.Button("").Label(tr("Conversation actions")).Menu(w.conversationMenu).Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start), s.Padding(4, 1)).Children(func() {
				ui.Text(func() string {
					if v := w.view.Get(); v != nil {
						return sessionTitle(v.Session)
					}
					return tr("New conversation")
				}).Style(s.TextColor(ink), s.FontWeight(s.Medium), ellipsis, s.Grow(1), s.FontSize(13.5)).TooltipTruncated()
			})
			ui.Show(func() bool { return !w.remote.Get() && !w.desktop.quick.Get() }, func() {
				iconButton(tr("Git"), gitIcon, func() { w.toggle("git") }).Style(s.When(func() bool { return w.panel.Get() == "git" }, s.TextColor(accent), s.Background(tint)))
			})
			iconButton(tr("Workspace files"), openIcon, func() { w.toggle("files") }).ContextMenu(w.workspaceMenu)
			iconButton(tr("Panels"), panelIcon, func() {
				if w.panel.Peek() != "" {
					w.panel.Set("")
				} else {
					tabs := w.tabs()
					if len(tabs) > 0 {
						if panel := w.studio.dock.Peek().current(); panel != "" {
							w.openPanel(panel)
						} else {
							w.openPanel(tabs[0].id)
						}
					}
				}
			}).ContextMenu(w.panelMenu).Style(s.When(func() bool { return w.panel.Get() != "" }, s.Background(tint)))
		})
		ui.Column().Style(fill).Children(func() {
			w.viewTabs()
			showTrace := func() bool { return !w.desktop.quick.Get() && w.studio.trajectory.Get() }
			ui.Show(showTrace, w.trajectoryView, func() {
				w.analysisBar()
				w.findBar()
				w.history()
			})
			w.taskBar()
			ui.Show(func() bool { return w.credentialWarning.Get() != "" }, func() { ui.Text(w.credentialWarning).Style(muted, s.Padding(8, 18)) })
			w.noticeBar()
			ui.Show(func() bool { return w.status.Get() == "In use" }, func() {
				ui.Row().Style(s.Align(s.Center), s.Padding(12, 20), s.Background(subtle), s.Gap(10)).Children(func() {
					ui.Text(tr("In use by another process · showing committed history only")).Style(muted, s.Grow(1))
					ui.Button(tr("Retry")).OnClick(w.resumeSelection)
				})
			}, func() { ui.Show(func() bool { return !showTrace() }, w.composer) })
			ui.Show(func() bool { return w.welcome() && !w.studio.trajectory.Get() }, func() {
				ui.Row().Style(s.Justify(s.Center), s.Gap(8), s.Margin(14, 0, 0, 0)).Children(func() {
					w.suggestion(tr("Understand a project"), tr("Help me understand this project."))
					w.suggestion(tr("Make a plan"), tr("Help me make a plan for…"))
				})
				ui.Spacer().Style(s.Basis(0), s.Grow(.91))
			})
		})
	})
}

// MyGo caches joined styles by identity for the lifetime of the window.
var suggestionStyle = s.Of(flat, s.Padding(0, 12), s.Height(32), s.Radius(16), s.Gap(6),
	s.BorderWidth(.5), s.BorderColor(hairline), s.Background(canvas.Alpha(.8)),
	s.TextColor(secondary), s.Hover(s.Background(subtle), s.BorderColor(line)))

func (w *Window) suggestion(name, text string) {
	ui.Button("").Label(name).Style(suggestionStyle).OnClick(func() {
		field := w.composerInput
		if field != nil && field.Valid() {
			field.Focus()
			field.ReplaceText(0, len([]rune(w.input.Peek())), text)
		}
	}).Children(func() {
		ui.Text(name).Style(s.FontSize(12.5))
		ui.Icon(diagonalIcon).Style(s.Width(13.5), s.Height(13.5))
	})
}

func (w *Window) conversationMenu(m *ui.Menu) {
	if v := w.view.Peek(); v != nil {
		w.sessionMenu(m, v.Session)
		m.Separator()
	}
	w.sessionOptions(m)
	m.Separator()
	m.Item(tr("Session goal")).Disabled(w.blocked()).OnClick(w.goal)
	m.Submenu(tr("Analysis"), w.analysisMenu)
	m.Submenu(tr("Panels"), w.panelMenu)
	m.Item(tr("New session")).OnClick(w.newSession)
	m.Submenu(tr("Workspaces"), w.workspaceMenu)
	m.Submenu(tr("Settings"), w.settingsMenu)
}

func (w *Window) noticeBar() {
	ui.Show(func() bool { return w.notice.Get() != "" }, func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(10), s.Background(side), s.Padding(8, 16)).Children(func() {
			ui.Text(w.notice).Selectable().Style(s.Grow(1), s.MaxLines(4))
			iconButton(tr("Dismiss"), closeIcon, func() { w.notice.Set("") })
		})
	})
}
