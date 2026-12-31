package workbench

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type navigation struct {
	nextOffset               int
	spaces                   *ui.Signal[[]client.Workspace]
	query                    *ui.Signal[string]
	archived, more           *ui.Signal[bool]
	listSeq                  uint64
	debounce                 *time.Timer
	rememberPath, rememberID string
	remembering              bool
}

func newNavigation() navigation {
	return navigation{spaces: ui.NewSignalFunc[[]client.Workspace](nil, nil), query: ui.NewSignal(""), archived: ui.NewSignal(false), more: ui.NewSignal(false)}
}

func (w *Window) loadSpaces(start bool) {
	if w.bundle.Core == "" {
		return
	}
	go func() {
		var spaces []client.Workspace
		err := client.Local(w.life, w.bundle.Core, "index", nil, &spaces)
		w.post(w.life, func() {
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			slices.SortStableFunc(spaces, func(a, b client.Workspace) int {
				if a.LastOpenedAt > b.LastOpenedAt {
					return -1
				}
				if a.LastOpenedAt < b.LastOpenedAt {
					return 1
				}
				return 0
			})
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
		err := client.Local(w.life, w.bundle.Core, "workspaces/active-session", client.Params{"path": path, "sessionId": id}, nil)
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

func (w *Window) list(initial bool) { w.listPage(initial, 0) }
func (w *Window) listPage(initial bool, offset int) {
	if w.peer == nil {
		return
	}
	n := &w.nav
	n.listSeq++
	seq := n.listSeq
	const limit = 100
	method := "session.list"
	p := client.Params{"limit": limit, "offset": offset, "includeArchived": n.archived.Peek()}
	if q := strings.TrimSpace(n.query.Peek()); q != "" {
		method = "session.search"
		p["query"] = q
	}
	ctx, c := w.link, w.peer
	last := ""
	if initial {
		if w.target.endpoint != "" {
			last = w.profileFor(w.target.endpoint).LastSession
		} else {
			for _, sp := range n.spaces.Peek() {
				if sp.Path == w.tree.info.Peek().Path || sp.Path == w.target.dir {
					last = sp.LastSessionID
					break
				}
			}
		}
	}
	fresh := false
	if pick := w.target.initialSession; initial && pick != nil {
		last, fresh = *pick, *pick == ""
	}
	go func() {
		var items []client.Session
		err := c.Call(ctx, method, p, &items)
		count := len(items)
		id := ""
		if initial && err == nil && !fresh {
			id, items = restoreSelection(ctx, c, items, last)
		}
		w.post(ctx, func() {
			if seq != n.listSeq {
				return
			}
			if err != nil {
				if initial {
					w.status.Set("Disconnected")
				}
				w.notice.Set(err.Error())
				return
			}
			n.more.Set(count == limit)
			n.nextOffset = offset + count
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
					w.selectSession("")
					w.notice.Set(tr("The selected session is no longer available."))
					return
				}
				w.selectSession(id)
			}
		})
	}()
}

func (w *Window) search() {
	if w.nav.debounce != nil {
		w.nav.debounce.Stop()
	}
	if w.link == nil || w.draftKey == "" {
		return
	}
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

func (w *Window) closeWorkspace(item client.Workspace) {
	w.confirm(tr("Close workspace"), item.Path+tr("\n\nSessions and files will be kept. The service checks for active work."), tr("Close workspace"), func() {
		ctx := w.life
		go func() {
			err := client.Local(ctx, w.bundle.Core, "close-workspace", client.Params{"id": item.ID}, nil)
			w.post(ctx, func() {
				if err != nil {
					w.notice.Set(err.Error())
					return
				}
				if w.target.dir == item.Path {
					w.leave()
				}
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
func (w *Window) navigation() {
	ui.Column().Style(fill, s.Background(side)).Children(func() {
		ui.Row().Style(bar).Children(func() {
			ui.Text("Lune").Style(s.FontSize(18), strong)
			ui.Spacer()
			iconButton(tr("New session"), plusIcon, w.newSession)
			menuIcon(tr("Workspaces"), folderIcon, w.workspaceMenu)
		})
		ui.Show(func() bool { return w.dir.Get() != "" }, func() {
			ui.Row().Style(s.Padding(4, 12), s.Gap(6), s.Align(s.Center)).Children(func() {
				ui.SearchField(w.nav.query).Placeholder(tr("Find sessions")).OnChange(w.search).OnSubmit(func() { w.list(false) }).Label(tr("Find sessions")).Style(s.Grow(1), s.MinWidth(0))
				iconButton(tr("Include archived"), archiveIcon, func() { w.nav.archived.Set(!w.nav.archived.Peek()); w.list(false) }).Style(s.When(w.nav.archived, s.Background(tint), s.TextColor(accent)))
			})
			ui.Button("").Menu(w.workspaceMenu).Label(tr("Switch workspace")).Style(flat, s.Justify(s.Start), s.Padding(10, 16)).Children(func() {
				ui.Text(func() string {
					if w.remote.Get() {
						return w.dir.Get()
					}
					return filepath.Base(w.dir.Get())
				}).Style(strong, ellipsis, s.Grow(1)).Tooltip(w.dir)
			})
			ui.List(w.sessions, func(item client.Session) string { return item.ID }, func(item client.Session, _ ui.ListRow) {
				title := sessionTitle(item)
				actions := func(m *ui.Menu) { w.sessionMenu(m, item) }
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Radius(8), s.Hover(s.Background(subtle)),
					s.When(func() bool { return w.selected.Get() == item.ID }, s.Background(tint), s.TextColor(accent))).ContextMenu(actions).Children(func() {
					ui.Button("").Label(title).Style(flat, s.Grow(1), s.Justify(s.Start), s.MinWidth(0), s.Padding(9, 12)).OnClick(func() { w.selectSession(item.ID) }).Children(func() {
						if item.Archived {
							ui.Icon(archiveIcon).Style(muted, s.Margin(0, 5))
						}
						ui.Text(title).Style(ellipsis).TooltipTruncated()
					})
					menuIcon(tr("Session actions"), moreIcon, actions)
				})
			}).RowStyle(s.Padding(1, 8)).Style(fill)
			ui.Show(w.nav.more, func() {
				ui.Button(tr("Load more")).Style(flat).OnClick(func() { w.listPage(false, w.nav.nextOffset) })
			})
		}, func() { ui.Spacer() })
		ui.Row().Style(s.Align(s.Center), s.Padding(10, 14), s.Gap(6)).Children(func() {
			menuIcon(tr("Settings"), settingsIcon, w.settingsMenu)
			ui.Text(func() string { return tr(w.status.Get()) }).Style(muted, ellipsis, s.Grow(1))
			iconButton(tr("Quick window"), quickIcon, w.toggleQuick)
		})
	})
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

// A pinned session can be older than the first page. Keep pagination based
// on the number returned by session.list, not the extra row shown locally.
func restoreSelection(ctx context.Context, c client.Caller, items []client.Session, last string) (string, []client.Session) {
	if last != "" {
		if slices.ContainsFunc(items, func(item client.Session) bool { return item.ID == last }) {
			return last, items
		}
		var old client.Session
		if err := c.Call(ctx, "session.get", client.Params{"sessionId": last}, &old); err == nil && old.ID == last && !old.Archived {
			return last, append([]client.Session{old}, items...)
		}
	}
	if len(items) > 0 {
		return items[0].ID, items
	}
	return "", items
}
