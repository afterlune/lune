package workbench

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type turnLink struct{ execution, query string }

type navigation struct {
	link                     turnLink
	indexSeq                 uint64
	loading                  *ui.Signal[bool]
	problem, indexProblem    *ui.Signal[string]
	isolated                 *ui.Signal[[]local.Isolation]
	searching                *ui.Signal[bool]
	nextOffset               int
	spaces                   *ui.Signal[[]local.Workspace]
	query                    *ui.Signal[string]
	archived, more           *ui.Signal[bool]
	listSeq                  uint64
	debounce                 *time.Timer
	rememberPath, rememberID string
	remembering              bool
}

func newNavigation() navigation {
	return navigation{loading: ui.NewSignal(false), problem: ui.NewSignal(""), indexProblem: ui.NewSignal(""), isolated: ui.NewSignalFunc[[]local.Isolation](nil, slices.Equal), searching: ui.NewSignal(false), spaces: ui.NewSignalFunc[[]local.Workspace](nil, nil), query: ui.NewSignal(""), archived: ui.NewSignal(false), more: ui.NewSignal(false)}
}

func (w *Window) loadSpaces(start bool) {
	if w.bundle.Core == nil {
		return
	}
	w.nav.indexSeq++
	seq := w.nav.indexSeq
	go func() {
		spaces, err := w.bundle.Core.Workspaces(w.life)
		w.post(w.life, func() {
			if seq != w.nav.indexSeq {
				return
			}
			if err != nil {
				w.nav.indexProblem.Set(tr("Workspace list unavailable"))
				return
			}
			w.nav.indexProblem.Set("")
			w.nav.spaces.Set(spaces)
			if start && w.workspace == nil {
				for _, sp := range spaces {
					if sp.IsOpen {
						w.open(sp.Path)
						return
					}
				}
			}
		})
	}()
}

// Remember only committed session identities. Serial writes prevent a slow
// filesystem from restoring the penultimate selection on the next launch.
func (w *Window) remember(id string) {
	n := &w.nav
	if id == "" {
		return
	}
	if w.target.endpoint != "" {
		if err := w.remoteProfiles.Last(w.target.endpoint, id); err != nil {
			w.notice.Set(err.Error())
		}
		w.reloadProfiles()
		return
	}
	n.rememberPath, n.rememberID = w.target.dir, id
	if n.remembering {
		return
	}
	w.saveSelection()
}
func (w *Window) saveSelection() {
	n := &w.nav
	path, id := n.rememberPath, n.rememberID
	n.rememberID = ""
	n.remembering = true
	go func() {
		err := w.bundle.Core.Request(w.life, "workspaces/active-session", client.Params{"path": path, "sessionId": id}, nil)
		w.post(w.life, func() {
			n.remembering = false
			if n.rememberID != "" {
				w.saveSelection()
				return
			}
			if err != nil && w.target.dir == path {
				w.notice.Set(err.Error())
			}
		})
	}()
}

const sessionPageSize = 100

type sessionPage struct {
	items []client.Session
	err   error
}

func readSessions(ctx context.Context, c client.Caller, query string, archived bool, offset int) *sessionPage {
	method := "session.list"
	p := client.Params{"limit": sessionPageSize, "offset": offset, "includeArchived": archived}
	if query != "" {
		method = "session.search"
		p["query"] = query
	}
	var page sessionPage
	page.err = c.Call(ctx, method, p, &page.items)
	return &page
}

func (w *Window) list(initial bool) { w.listPage(initial, 0, nil) }
func (w *Window) listPage(initial bool, offset int, first *sessionPage) {
	if w.peer == nil {
		return
	}
	n := &w.nav
	if !initial && w.draftKey == "" {
		return
	}
	if n.debounce != nil {
		n.debounce.Stop()
		n.debounce = nil
	}
	n.loading.Set(true)
	n.problem.Set("")
	n.listSeq++
	seq := n.listSeq
	archived := n.archived.Peek()
	query := strings.TrimSpace(n.query.Peek())
	ctx, c := w.link, w.peer
	last := ""
	if initial {
		if w.target.endpoint != "" {
			last = w.profileFor(w.target.endpoint).LastSession
		} else if local := c.Local(); local != nil {
			last = local.LastSessionID
		}
	}
	fresh := false
	if initial {
		// An explicit selection wins over the view left open in this
		// process. A new draft has no ID in the shared workspace index.
		if pick := w.target.initialSession; pick != nil {
			last, fresh = *pick, *pick == ""
		} else if t := w.tools(); t.scope != "" && t.scope == w.scope {
			last, fresh = t.selected, t.selected == ""
		} else if w.private != nil {
			if pending := w.loadDraftBackup(w.scope + "\x00"); pending.present {
				last, fresh = "", true
			}
		}
	}
	apply := func(items []client.Session, count int, id string, err error) {
		if seq != n.listSeq {
			return
		}
		n.loading.Set(false)
		if err != nil {
			if initial {
				w.status.Set("Disconnected")
			}
			n.problem.Set(tr("Session list unavailable"))
			w.notice.Set(err.Error())
			return
		}
		n.more.Set(count == sessionPageSize)
		n.nextOffset = offset + count
		if !initial && query == "" && offset == 0 && count == sessionPageSize {
			if v := w.view.Peek(); v != nil && (archived || !v.Session.Archived) && !slices.ContainsFunc(items, func(s client.Session) bool { return s.ID == v.Session.ID }) {
				items = append([]client.Session{v.Session}, items...)
			}
		}
		if offset > 0 {
			prev := w.sessions.Peek()
			joined := slices.Clone(prev)
			for _, item := range items {
				if !slices.ContainsFunc(prev, func(s client.Session) bool { return s.ID == item.ID }) {
					joined = append(joined, item)
				}
			}
			items = joined
		}
		w.sessions.Set(items)
		if initial {
			pick := w.target.initialSession
			w.target.initialSession = nil
			if pick != nil && id != *pick {
				w.target.onSelection = nil
				w.target.reveal = turnLink{}
				w.selectSession("")
				w.notice.Set(tr("The selected session is no longer available."))
				return
			}
			w.selectSession(id)
			w.nav.link = w.target.reveal
			w.target.reveal = turnLink{}
			if w.nav.query.Peek() != "" && query == "" {
				w.list(false)
			}
			if run := w.target.onSelection; run != nil {
				w.target.onSelection = nil
				if w.ready.Peek() {
					run()
				} else {
					w.task.afterJoin = run
				}
			}
		}
	}
	if query != "" || archived {
		first = nil
	}
	if first != nil {
		id, found := selectionOnPage(first.items, last)
		if fresh || first.err != nil || found {
			if fresh {
				id = ""
			}
			apply(first.items, len(first.items), id, first.err)
			return
		}
	}
	go func() {
		page := first
		if page == nil {
			page = readSessions(ctx, c, query, archived, offset)
		}
		count := len(page.items)
		id := ""
		if initial && page.err == nil && !fresh {
			id, page.items = restoreSelection(ctx, c, page.items, last, archived)
		}
		w.post(ctx, func() { apply(page.items, count, id, page.err) })
	}()
}

func (w *Window) search() {
	if w.nav.debounce != nil {
		w.nav.debounce.Stop()
	}
	if w.link == nil || w.draftKey == "" {
		return
	}
	w.nav.listSeq++
	w.nav.loading.Set(true)
	w.nav.problem.Set("")
	ctx := w.link
	w.nav.debounce = time.AfterFunc(160*time.Millisecond, func() { w.post(ctx, func() { w.list(false) }) })
}

func (w *Window) workspaceMenu(m *ui.Menu) {
	m.Item(tr("Open workspace…")).OnClick(w.choose)
	m.Item(tr("Open by path…")).OnClick(w.openPath)
	m.Item(tr("Local settings…")).OnClick(func() { w.localSettings("") })
	m.Submenu(tr("Remote services"), w.remoteMenu)
	items := w.nav.spaces.Peek()
	if len(items) > 0 {
		m.Separator()
	}
	for _, item := range items {
		name := item.Name
		if name == "" {
			name = filepath.Base(item.Path)
		}
		if item.Path == w.target.dir {
			m.Item(name).Subtitle(item.Path).Checked(true)
			continue
		}
		m.Submenu(name, func(sub *ui.Menu) {
			sub.Item(tr("Open")).Subtitle(item.Path).OnClick(func() { w.open(item.Path) })
			sub.Item(tr("New session")).OnClick(func() { w.openSession(item.Path, "") })
			for _, session := range item.Sessions {
				if session.Archived || session.SessionID == "" {
					continue
				}
				title := session.Title
				if title == "" {
					title = session.SessionID
				}
				sub.Item(title).OnClick(func() { w.openSession(item.Path, session.SessionID) })
			}
			if item.IsOpen {
				sub.Separator()
				sub.Item(tr("Close workspace")).OnClick(func() { w.closeWorkspace(item) })
			}
		})
	}
	for _, item := range items {
		if item.Path == w.target.dir {
			m.Separator()
			m.Item(tr("Close workspace")).OnClick(func() { w.closeWorkspace(item) })
			break
		}
	}
}

func (w *Window) openSession(dir, id string) {
	w.connect(target{dir: filepath.Clean(dir), initialSession: &id})
}

func (w *Window) closeWorkspace(item local.Workspace) {
	docs := w.tree.docs.Peek()
	if w.target.dir != item.Path {
		docs = nil
		if t := w.studio.spaces[item.Path]; t != nil {
			docs = t.docs
		}
	}
	w.beforeCloseDocs(docs, func() { w.confirmWorkspaceClose(item) })
}

func (w *Window) confirmWorkspaceClose(item local.Workspace) {
	w.confirm(tr("Close workspace"), item.Path+tr("\n\nSessions and files will be kept. Workspaces with active tasks stay open."), tr("Close workspace"), func() {
		ctx := w.life
		var current *client.Client
		if w.target.dir == item.Path && w.peer != nil {
			current = w.peer
			w.closeLink()
			w.ready.Set(false)
			w.peer = nil
		}
		go func() {
			if current != nil && current.Detach(ctx) != nil {
				return
			}
			err := w.bundle.Core.Request(ctx, "close-workspace", client.Params{"id": item.ID}, nil)
			w.post(ctx, func() {
				if err != nil {
					if current != nil && w.target.dir == item.Path && w.link.Err() != nil {
						w.attach()
					}
					w.notice.Set(err.Error())
					return
				}
				if w.target.dir == item.Path {
					w.leave()
				}
				if t := w.studio.spaces[item.Path]; t != nil {
					w.persistEditors(t.scope, nil)
					delete(w.editors, t.scope)
				}
				w.releaseTools(item.Path)
				w.loadSpaces(false)
			})
		}()
	})
}

var (
	moreIcon    = shape("M5 12h.2m6.8 0h.2m6.8 0h.2")
	archiveIcon = shape("M4 8h16v12H4ZM3 4h18v4H3ZM10 12h4")
)

func menuIcon(label string, icon *ui.SVG, build func(*ui.Menu)) ui.Element {
	return ui.Button("").Menu(build).Label(label).Tooltip(label).Style(flat, s.Width(31), s.Height(31), s.Padding(0), s.Justify(s.Center)).Children(func() {
		ui.Icon(icon).Style(s.Width(17), s.Height(17))
	})
}

var (
	searchIcon  = shape("M17 10a7 7 0 1 1-14 0 7 7 0 0 1 14 0M15 15l6 6")
	composeIcon = shape("M12 4H5q-2 0-2 2v13q0 2 2 2h13q2 0 2-2v-7M16 5l3 3M9 13l10-10 3 3-10 10-4 1Z")
	coreIcon    = shape("M7 7l-5 5 5 5m10-10 5 5-5 5M14 4l-4 16")
	reveal      = s.Of(s.Opacity(0), s.GroupHover(s.Opacity(1)), s.GroupFocusWithin(s.Opacity(1)), feedback)
)

func (w *Window) rail() {
	ui.Column().Style(s.Width(56), s.NoShrink(true), s.Align(s.Center), s.Padding(10, 0), s.Gap(6), s.Background(side), s.BorderWidth(0, 1, 0, 0), s.BorderColor(hairline), s.TextColor(secondary)).Children(func() {
		iconButton(tr("Sessions"), sidebarIcon, w.toggleSidebar)
		iconButton(tr("New session"), composeIcon, w.newSession)
		iconButton(tr("Commands"), searchIcon, w.palette)
		iconButton(tr("Task center"), pulseIcon, w.taskCenter)
		menuIcon(tr("Workspaces"), folderIcon, w.workspaceMenu)
		ui.Spacer()
		menuIcon(tr("Settings"), settingsIcon, w.settingsMenu)
	})
}

func (w *Window) navigation() {
	ui.Column().Style(fill, s.Background(side), s.TextColor(ink)).Children(func() {
		ui.Row().Style(bar, s.Padding(0, 10), s.Gap(1), s.TextColor(secondary)).Children(func() {
			if w.desktop.native {
				ui.Text(tr("Sessions")).Style(strong, s.TextColor(ink), s.FontSize(15), s.Margin(0, 8))
			} else {
				ui.Icon(moonIcon).Style(s.Width(22), s.Height(22), s.TextColor(accent), s.Margin(0, 7))
				ui.Text("Lune").Style(strong, s.TextColor(ink), s.FontSize(18))
			}
			ui.Spacer()
			iconButton(tr("Sessions"), sidebarIcon, w.toggleSidebar)
			iconButton(tr("Find sessions"), searchIcon, func() {
				enabled := !w.nav.searching.Peek()
				w.nav.searching.Set(enabled)
				if !enabled && (w.nav.query.Peek() != "" || w.nav.archived.Peek()) {
					w.nav.query.Set("")
					w.nav.archived.Set(false)
					w.list(false)
				}
			})
		})
		ui.Column().Style(s.Padding(0, 10)).Children(func() {
			ui.Button("").Label(tr("New conversation")).OnClick(w.newSession).Style(flat, s.Background(canvas.Alpha(.8)), s.Height(38), s.Radius(11), s.Gap(6), s.BorderWidth(.7), s.BorderColor(line), s.Hover(s.Background(hover))).Children(func() {
				ui.Icon(composeIcon).Style(s.Width(15), s.Height(15))
				ui.Text(tr("New conversation")).Style(s.FontWeight(s.Medium), s.FontSize(13.5))
			})
			ui.Column().Style(s.Margin(14, 0, 7, 0), s.Gap(2)).Children(func() {
				for _, item := range []struct {
					label string
					icon  *ui.SVG
					run   func()
				}{
					{"Search", searchIcon, func() { w.nav.searching.Set(true); w.loadSpaces(false) }},
					{"Task center", pulseIcon, w.taskCenter},
					{"Automations", clockIcon, w.automations},
					{"Recovery center", refreshIcon, w.recoveryCenter},
					{"Agent team", botIcon, func() {
						if w.target.label() == "" {
							w.choose()
							return
						}
						w.openPanel("agents")
					}},
					{"Commands", terminalIcon, w.palette},
				} {
					ui.Button("").Label(tr(item.label)).Style(flat, s.Height(34), s.Justify(s.Start), s.Gap(10)).OnClick(item.run).Children(func() {
						ui.Icon(item.icon).Style(s.Width(16), s.Height(16))
						ui.Text(tr(item.label)).Style(s.FontSize(14))
					})
				}
			})
			ui.Show(w.nav.searching, func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(4), s.Margin(10, 0, 0, 0)).Children(func() {
					ui.SearchField(w.nav.query).Placeholder(tr("Find sessions")).OnChange(w.search).OnSubmit(func() { w.list(false) }).Label(tr("Find sessions")).Style(field, s.Height(32), s.Grow(1), s.MinWidth(0)).Focus()
					iconButton(tr("Include archived"), archiveIcon, func() { w.nav.archived.Set(!w.nav.archived.Peek()); w.list(false) }).Style(s.When(w.nav.archived, s.Background(tint)))
				})
			})
			ui.Row().Style(s.Align(s.Center), s.Height(32), s.Margin(11, 0, 4, 0), s.Padding(0, 2, 0, 7), s.TextColor(quiet)).Children(func() {
				ui.Text(tr("Workspaces")).Style(s.FontSize(12), s.FontWeight(s.Medium))
				ui.Spacer()
				menuIcon(tr("Sort"), moreIcon, func(m *ui.Menu) {
					for i, label := range []string{"Recent", "Alphabetical"} {
						m.Item(tr(label)).Checked(w.studio.Alphabetic == (i == 1)).OnClick(func() { w.studio.Alphabetic = i == 1; w.reviseLayout() })
					}
				})
				menuIcon(tr("Switch workspace"), plusIcon, w.workspaceMenu)
			})
		})
		w.workspaceTree()
		ui.Column().Style(s.Padding(7, 0, 8, 0), s.Margin(0, 10), s.BorderWidth(.5, 0, 0, 0), s.BorderColor(hairline)).Children(func() {
			ui.Button("").Menu(w.workspaceMenu).Label(tr("Workspaces")).Style(flat, s.Gap(9), s.Height(46), s.Padding(0, 7)).Children(func() {
				ui.Icon(func() *ui.SVG {
					if w.remote.Get() {
						return remoteIcon
					}
					return coreIcon
				}).Style(s.Width(14), s.Height(14), s.TextColor(secondary))
				ui.Column().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
					ui.Text(func() string {
						if w.remote.Get() {
							return tr("Remote Core")
						}
						return tr("Local Core")
					}).Style(s.FontSize(12), s.FontWeight(s.Medium))
					_, mono := fonts()
					ui.Text(w.workspaceName).Style(ellipsis, s.Font(mono), s.FontSize(10.5), s.TextColor(secondary)).Tooltip(w.dir)
				})
				ui.Box().Style(s.Width(7), s.Height(7), s.Radius(4), s.Background(warnColor), s.When(w.ready, s.Background(okColor))).Tooltip(func() string { return tr(w.status.Get()) })
			})
			ui.Button("").OnClick(func() { w.localSettings("") }).ContextMenu(w.settingsMenu).Label(tr("Settings")).Style(flat, s.Gap(9), s.Height(36), s.Padding(0, 7), s.Justify(s.Start)).Children(func() {
				ui.Icon(settingsIcon).Style(s.Width(15), s.Height(15))
				ui.Text(tr("Settings")).Style(s.FontSize(13), s.FontWeight(s.Medium))
			})
		})
	})
}

func (w *Window) workspaceTree() {
	type row struct {
		dir, title, id                        string
		session                               *client.Session
		workspace, active, expanded, archived bool
		status, age                           string
	}
	rows := ui.NewMemoFunc(func() []row {
		_ = w.studio.changed.Get()
		dir := w.dir.Get()
		if w.remote.Get() {
			dir = w.toolKey()
		}
		q := strings.ToLower(strings.TrimSpace(w.nav.query.Get()))
		groups := []local.Workspace{{Path: dir, Name: w.workspaceName()}}
		if !w.remote.Get() {
			for _, sp := range w.nav.spaces.Get() {
				if sp.Path == dir || sp.Path == w.tree.info.Get().Path {
					groups[0].ID = sp.ID
					groups[0].Sessions = sp.Sessions
					continue
				}
				if !sp.IsOpen && q == "" {
					continue
				}
				if sp.Name == "" {
					sp.Name = filepath.Base(sp.Path)
				}
				sp.Name = w.projectLabel(sp.Path, sp.Name)
				groups = append(groups, sp)
			}
		}
		slices.SortStableFunc(groups, func(a, b local.Workspace) int { return w.order(a.Path, b.Path, a.Name, b.Name) })
		var list []row
		for _, sp := range groups {
			active := sp.Path == dir
			show := q != "" || !w.studio.Collapsed[sp.Path]
			group := row{dir: sp.Path, title: sp.Name, id: sp.ID, workspace: true, active: active, expanded: show}
			if sp.Path == "" {
				continue
			}
			if !show {
				list = append(list, group)
				continue
			}
			byID := map[string]local.WorkspaceSession{}
			var children []row
			for _, item := range sp.Sessions {
				if item.SessionID == "" {
					continue
				}
				if active {
					byID[item.SessionID] = item
					continue
				}
				if item.Archived && !w.nav.archived.Get() || q != "" && !strings.Contains(strings.ToLower(item.Title+" "+item.SessionID+" "+sp.Name+" "+sp.Path), q) {
					continue
				}
				children = append(children, row{dir: sp.Path, title: sessionTitle(client.Session{Title: item.Title}), id: item.SessionID, archived: item.Archived, status: item.TaskStatus, age: relativeTime(item.UpdatedAt)})
			}
			if active {
				sessions := w.sessions.Get()
				for i := range sessions {
					session := &sessions[i]
					stamp, _ := time.Parse(time.RFC3339Nano, session.UpdatedAt)
					state := byID[session.ID].TaskStatus
					if session.ID == w.selected.Get() {
						if v := w.view.Get(); v != nil {
							state = v.State.Task.Status
							if len(v.Pending) > 0 {
								state = "waiting"
							} else if len(v.State.Queue) > 0 && state == "idle" {
								state = "queued"
							}
						}
						if w.status.Get() == "In use" {
							state = "occupied"
						}
					}
					children = append(children, row{dir: dir, title: sessionTitle(*session), id: session.ID, session: session, status: state, age: relativeTime(stamp.UnixMilli()), archived: session.Archived})
				}
			}
			if !active && q != "" && len(children) == 0 {
				continue
			}
			slices.SortStableFunc(children, func(a, b row) int { return w.order(sp.Path+"\x00"+a.id, sp.Path+"\x00"+b.id, a.title, b.title) })
			list = append(list, group)
			list = append(list, children...)
		}
		return list
	}, nil)
	key := func(r row) string {
		if r.workspace {
			return "workspace:" + r.dir
		}
		return noticeKey(r.dir, r.id)
	}
	ui.Show(func() bool { return w.nav.problem.Get() != "" || w.nav.indexProblem.Get() != "" && !w.remote.Get() }, func() {
		ui.Button(func() string {
			if p := w.nav.problem.Get(); p != "" {
				return p + " · " + tr("Retry")
			}
			return w.nav.indexProblem.Get() + " · " + tr("Retry")
		}).Style(flat, muted, s.TextColor(danger)).OnClick(func() {
			if !w.remote.Peek() {
				w.loadSpaces(false)
			}
			w.list(w.draftKey == "")
		})
	})
	ui.Show(func() bool { return w.nav.loading.Get() && (w.nav.query.Get() != "" || len(w.sessions.Get()) == 0) }, func() {
		ui.Text(tr("Loading…")).Style(muted, s.Padding(4, 18))
	})
	ui.Show(func() bool {
		return strings.TrimSpace(w.nav.query.Get()) != "" && !w.nav.loading.Get() && w.nav.problem.Get() == "" && (w.remote.Get() || w.nav.indexProblem.Get() == "") && !slices.ContainsFunc(rows.Get(), func(r row) bool { return !r.workspace })
	}, func() { ui.Text(tr("No matching sessions")).Style(muted, s.Padding(6, 18)) })
	list := ui.List(rows, key, func(r row, _ ui.ListRow) {
		if r.workspace {
			tooltip := r.dir
			if w.remote.Peek() {
				tooltip = w.target.endpoint
			}
			ui.Button("").Label(r.title).Tooltip(tooltip).Style(flat, s.Grow(1), s.MinWidth(0), s.Height(32), s.Gap(5), s.Padding(0, 7), s.Justify(s.Start), s.When(r.active, s.TextColor(accent))).OnClick(func() {
				if strings.TrimSpace(w.nav.query.Peek()) != "" {
					return
				}
				if w.studio.Collapsed[r.dir] {
					delete(w.studio.Collapsed, r.dir)
				} else {
					w.studio.Collapsed[r.dir] = true
				}
				w.reviseLayout()
			}).ContextMenu(func(m *ui.Menu) {
				w.pin(m, r.dir)
				m.Item(tr("New session")).OnClick(func() {
					if r.active {
						w.newSession()
					} else {
						w.openSession(r.dir, "")
					}
				})
				if !w.remote.Peek() {
					m.Item(tr("Open folder")).OnClick(func() { w.open(r.dir) })
					if r.id != "" {
						m.Item(tr("Close workspace")).OnClick(func() { w.closeWorkspace(local.Workspace{Path: r.dir, ID: r.id}) })
					}
				}
			}).Children(func() {
				arrow := rightIcon
				if r.expanded {
					arrow = downIcon
				}
				ui.Icon(arrow).Style(s.Width(11), s.Height(11), s.TextColor(secondary))
				ui.Icon(folderIcon).Style(s.Width(14), s.Height(14))
				ui.Text(r.title).Style(ellipsis, s.FontSize(13), s.When(r.active, strong))
				ui.Show(func() bool { return w.unread(r.dir, "") }, func() { ui.Box().Style(s.Width(6), s.Height(6), s.Background(accent), s.Radius(3)) })
				ui.Spacer()
				if !r.active {
					iconButton(tr("Open workspace"), openIcon, func() { w.open(r.dir) }).Style(s.Width(25))
				}
			})
			return
		}
		selected := func() bool { return r.session != nil && w.selected.Get() == r.id }
		actions := func(m *ui.Menu) {
			w.pin(m, r.dir+"\x00"+r.id)
			if r.session == nil {
				m.Item(tr("Open")).OnClick(func() { w.openSession(r.dir, r.id) })
			}
			if r.session != nil {
				w.sessionMenu(m, *r.session)
			}
		}
		ui.Row().Group().Style(s.Grow(1), s.MinWidth(0), s.Padding(0, 0, 0, 5)).Children(func() {
			ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Radius(10), s.Align(s.Center), s.Hover(s.Background(hover)), s.When(selected, s.Background(tint))).ContextMenu(actions).Children(func() {
				ui.Button("").Label(r.title).Style(flat, s.Grow(1), s.Height(32), s.MinWidth(0), s.Justify(s.Start), s.Padding(0, 2, 0, 9), s.Gap(4), s.Hover(s.Background(s.Transparent))).OnClick(func() {
					dest := turnLink{query: strings.ToLower(strings.TrimSpace(w.nav.query.Peek()))}
					if r.session != nil {
						w.locateSession(r.id, dest)
					} else {
						w.connect(target{dir: r.dir, initialSession: &r.id, reveal: dest, includeArchived: r.archived})
					}
				}).Children(func() {
					if w.studio.Pins[r.dir+"\x00"+r.id] {
						ui.Text("•").Style(s.TextColor(accent))
					}
					if r.archived {
						ui.Icon(archiveIcon).Style(muted)
					}
					ui.Show(func() bool { return w.unread(r.dir, r.id) }, func() { ui.Box().Style(s.Width(6), s.Height(6), s.Background(accent), s.Radius(3)) })
					ui.Text(r.title).Style(ellipsis, s.FontSize(13.5), s.Grow(1), s.When(selected, strong)).TooltipTruncated()
					color := quiet
					caption := r.age
					status := r.status
					if current, ok := w.updates.live.Get()[noticeKey(r.dir, r.id)]; ok {
						status = current.Status
						if current.Waiting != "" {
							status = "waiting"
						}
						if current.Occupied {
							status = "occupied"
						}
					}
					switch status {
					case "running", "active", "queued":
						color = accent
						caption = "●"
					case "waiting", "paused", "occupied":
						color = warnColor
						caption = "◷"
					case "failed":
						color = danger
						caption = "!"
					}
					ui.Text(caption).Style(s.FontSize(11), s.TextColor(color)).Tooltip(tr(status))
				})
				if r.session != nil {
					menuIcon(tr("Session actions"), moreIcon, actions).Style(reveal, s.Width(22), s.Height(24))
				}
			})
		})
	}).RowStyle(s.Padding(1, 10)).Style(fill)
	// Search can temporarily expand every group. Restore the first visible
	// identity only after the unfiltered list has arrived.
	var first string
	var searching bool
	ui.AfterFrame(func() {
		if w.nav.query.Peek() != "" {
			searching = true
			return
		}
		if w.nav.loading.Peek() {
			return
		}
		current := rows.Peek()
		if searching {
			searching = false
			if i := slices.IndexFunc(current, func(r row) bool { return key(r) == first }); i >= 0 {
				list.ScrollTo(i, s.Start)
			}
			return
		}
		if i, end := list.Visible(); i < end && i >= 0 && i < len(current) {
			first = key(current[i])
		}
	})
	ui.Show(w.nav.more, func() {
		ui.Button(tr("Load more")).Style(flat).OnClick(func() { w.listPage(false, w.nav.nextOffset, nil) })
	})
}

func (w *Window) locateSession(id string, link turnLink) {
	if w.selected.Peek() != id {
		w.selectSession(id)
	}
	w.nav.link = link
	w.revealTurn()
}

// Resolve links against committed rows of the selected session, including
// read-only snapshots from another process. Never match a session by title.
func (w *Window) revealTurn() {
	link, v := w.nav.link, w.view.Peek()
	if link == (turnLink{}) || v == nil || v.Session.ID != w.selected.Peek() {
		return
	}
	w.nav.link = turnLink{}
	for _, m := range w.rows.Peek() {
		if link.execution != "" {
			if m.execution != link.execution {
				continue
			}
		} else if m.text == nil || m.role != "user" && m.role != "assistant" || !strings.Contains(strings.ToLower(m.text.Peek()), link.query) {
			continue
		}
		w.showChat(m.key)
		return
	}
	if link.execution != "" && !slices.ContainsFunc(v.State.Queue, func(q client.QueuedTurn) bool { return q.ExecutionID == link.execution }) {
		w.notice.Set(tr("This turn is no longer in retained history"))
	}
}

func sessionTitle(item client.Session) string {
	if item.Title == "" {
		return tr("New session")
	}
	return item.Title
}

func (w *Window) newSession() {
	if w.target.label() == "" {
		w.choose()
		return
	}
	w.selectSession("")
}

// selectionOnPage never performs I/O. Only a saved selection outside the
// initial page needs an asynchronous session.get.
func selectionOnPage(items []client.Session, last string) (string, bool) {
	if last != "" {
		return last, slices.ContainsFunc(items, func(item client.Session) bool { return item.ID == last })
	}
	if len(items) > 0 {
		return items[0].ID, true
	}
	return "", true
}

// A pinned session can be older than the first page. Keep pagination based
// on the number returned by session.list, not the extra row shown locally.
func restoreSelection(ctx context.Context, c client.Caller, items []client.Session, last string, includeArchived bool) (string, []client.Session) {
	if id, found := selectionOnPage(items, last); found {
		return id, items
	}
	var old client.Session
	if err := c.Call(ctx, "session.get", client.Params{"sessionId": last}, &old); err == nil && old.ID == last && (includeArchived || !old.Archived) {
		return last, append([]client.Session{old}, items...)
	}
	id, _ := selectionOnPage(items, "")
	return id, items
}
