package workbench

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

type fileTree struct {
	problem     *ui.Signal[string]
	previous    string
	docs        *ui.Signal[[]*document]
	width       *ui.Signal[float32]
	hidden      *ui.Signal[bool]
	reading     uint64
	readPending bool

	info     *ui.Signal[client.Location]
	dirs     map[string]*client.Directory
	loading  map[string]bool
	loaded   map[string]int
	expanded map[string]bool
	filter   *ui.Signal[string]
	entries  *ui.Signal[[]treeRow]
	file     *ui.Signal[string]
	preview  *ui.Signal[*editor.State]
	version  uint64

	index    *ui.Signal[*pathIndex]
	indexing bool
	matches  *ui.Signal[[]string]
	choice   *ui.Signal[int]
}
type treeRow struct {
	path, kind string
	depth      int
	open       bool
}

func newFileTree() *fileTree {
	return &fileTree{problem: ui.NewSignal(""), docs: ui.NewSignalFunc[[]*document](nil, nil), width: ui.NewSignal(float32(172)), hidden: ui.NewSignal(false), info: ui.NewSignal(client.Location{}),
		dirs: map[string]*client.Directory{}, loading: map[string]bool{}, loaded: map[string]int{}, expanded: map[string]bool{"": true},
		filter: ui.NewSignal(""), entries: ui.NewSignalFunc[[]treeRow](nil, slices.Equal),
		file: ui.NewSignal(""), preview: ui.NewSignal[*editor.State](nil),
		index: ui.NewSignal[*pathIndex](nil), matches: ui.NewSignalFunc[[]string](nil, slices.Equal), choice: ui.NewSignal(0),
	}
}
func directory(ctx context.Context, c client.Caller, dir string, offset int) (*client.Directory, error) {
	var page client.Directory
	if err := c.Call(ctx, "workspace.listDirectory", client.Params{"path": dir, "offset": offset}, &page); err != nil {
		return nil, err
	}
	if page.More && (page.NextOffset <= offset || page.NextOffset != offset+len(page.Items)) {
		return nil, errors.New(tr("invalid workspace file page"))
	}
	for _, item := range page.Items {
		if item.Name == "" || item.Name == "." || item.Name == ".." || strings.ContainsAny(item.Name, "/\\") || (item.Kind != "directory" && item.Kind != "file") {
			return nil, errors.New(tr("invalid directory entry"))
		}
	}
	return &page, nil
}

func (w *Window) folder(dir string, offset int) {
	f, ctx, c := w.tree, w.link, w.peer
	if f.loading[dir] || c == nil {
		return
	}
	f.loading[dir] = true
	version := f.version
	// Keep explicit pagination across invalidations, even if another
	// notification arrives before the first reload completes.
	keep := f.loaded[dir]
	go func() {
		page, err := directory(ctx, c, dir, offset)
		for err == nil && page.More && page.NextOffset < keep {
			var next *client.Directory
			next, err = directory(ctx, c, dir, page.NextOffset)
			if err == nil {
				page.Items = append(page.Items, next.Items...)
				page.NextOffset, page.More = next.NextOffset, next.More
			}
		}
		w.post(ctx, func() {
			if f.version != version {
				return
			}
			delete(f.loading, dir)
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			if prev := f.dirs[dir]; offset > 0 && prev != nil && prev.NextOffset == offset {
				page.Items = slices.Concat(prev.Items, page.Items)
			}
			f.dirs[dir] = page
			if offset > 0 || keep > 0 {
				f.loaded[dir] = len(page.Items)
			}
			f.rebuild()
			w.watchFolders()
			for _, e := range page.Items {
				p := path.Join(dir, e.Name)
				if e.Kind == "directory" && f.expanded[p] && f.dirs[p] == nil {
					w.folder(p, 0)
				}
			}
		})
	}()
}

func (f *fileTree) rebuild() {
	filter := strings.ToLower(f.filter.Peek())
	var rows []treeRow
	var visit func(string, int)
	visit = func(dir string, depth int) {
		d := f.dirs[dir]
		if d == nil {
			return
		}
		seen := map[string]bool{}
		for _, item := range d.Items {
			if strings.EqualFold(item.Name, ".git") || strings.EqualFold(item.Name, ".lune") {
				continue
			}
			p := path.Join(dir, item.Name)
			if seen[p] || item.Kind == "file" && !strings.Contains(strings.ToLower(p), filter) {
				continue
			}
			seen[p] = true
			open := item.Kind == "directory" && f.expanded[p]
			rows = append(rows, treeRow{p, item.Kind, depth, open})
			if open {
				visit(p, depth+1)
			}
		}
		if d.More {
			rows = append(rows, treeRow{dir, "more", depth, false})
		}
	}
	visit("", 0)
	f.entries.Set(rows)
}

func (w *Window) refreshFiles() {
	f := w.tree
	f.version++
	f.index.Set(nil)
	f.indexing = false
	clear(f.dirs)
	clear(f.loading)
	w.folder("", 0)
	// A directory notification must not supersede a request to reveal a line.
	if file := f.file.Peek(); file != "" && !f.readPending {
		w.previewFile(file)
	}
}

func readOnlyEditor(name, text string) *editor.State {
	b := editor.NewBuffer(text)
	b.SetLanguage(editor.LanguageForText(name, text))
	return &editor.State{Buffer: b, ReadOnly: true}
}

func (w *Window) insertPath(p string) {
	if w.composerInput == nil || !w.composerInput.Valid() {
		return
	}
	field := w.composerInput
	field.Focus()
	a, b := field.TextSelection()
	field.ReplaceText(a, b, "@"+p+" ")
}

var (
	refreshIcon  = shape("M20 10a8 8 0 1 0-1 7M20 4v6h-6")
	documentIcon = shape("M5 3h9l5 5v13H5ZM14 3v5h5M8 12h8M8 16h6")
)

func (w *Window) fileBrowser() {
	w.fileShortcuts()
	f := w.tree
	ui.Row().Style(s.Height(36), s.Padding(0, 6), s.Gap(3), s.Align(s.Center), s.Background(subtle)).Children(func() {
		iconButton(tr("Files"), folderIcon, func() { f.hidden.Set(!f.hidden.Peek()) }).Style(s.Width(26))
		ui.Row().Style(fill, s.Align(s.Center), s.Gap(3), s.Overflow(s.ScrollX)).Children(func() {
			ui.Dynamic(func() {
				for _, d := range f.docs.Get() {
					w.documentTab(d)
				}
			})
		})
		menuIcon(tr("Recently closed"), clockIcon, func(m *ui.Menu) {
			var any bool
			for _, name := range w.tools().closed {
				if f.document(name) != nil {
					continue
				}
				if !any {
					m.Item(tr("Reopen closed file")).OnClick(func() { w.previewFile(name) })
					m.Separator()
				}
				any = true
				m.Item(name).OnClick(func() { w.previewFile(name) })
			}
			if !any {
				m.Item(tr("No closed files")).Disabled(true)
			}
		}).Style(s.Width(25))
		iconButton(tr("Quick open"), searchIcon, func() { w.searchWorkspace(false) }).Style(s.Width(25))
		iconButton(tr("Refresh files"), refreshIcon, w.refreshFiles).Style(s.Width(25))
	})
	ui.Split(f.width, func() {
		ui.Column().Style(fill, s.MinWidth(0)).Children(func() {
			ui.SearchField(f.filter).Placeholder(tr("Filter loaded files…")).OnChange(f.rebuild).Style(s.Margin(4, 8), s.FontSize(12.5), s.Background(side), s.BorderWidth(0), s.Height(28))
			ui.List(f.entries, func(e treeRow) string { return e.kind + ":" + e.path }, func(e treeRow, _ ui.ListRow) {
				if e.kind == "more" {
					ui.Button(tr("Load more")).Style(flat).OnClick(func() {
						if d := f.dirs[e.path]; d != nil {
							w.folder(e.path, d.NextOffset)
						}
					})
					return
				}
				click := func() {
					if e.kind == "file" {
						w.previewFile(e.path)
						return
					}
					f.expanded[e.path] = !e.open
					f.rebuild()
					w.watchFolders()
					if !e.open && f.dirs[e.path] == nil {
						w.folder(e.path, 0)
					}
				}
				ui.Row().Group().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Radius(7), s.Padding(0, 4, 0, float32(min(100, 4+e.depth*16))), s.Hover(s.Background(hover)),
					s.When(func() bool { return f.file.Get() == e.path }, s.Background(tint))).ContextMenu(func(m *ui.Menu) {
					if e.kind == "directory" && !w.remote.Peek() {
						m.Item(tr("Open terminal here")).OnClick(func() { w.startShell(nil, e.path, "") })
					}
					m.Item(tr("Insert path")).OnClick(func() { w.insertPath(e.path) })
					m.Item(tr("Copy path")).OnClick(func() { w.ui.Clipboard().SetText(e.path) })
					m.Item(tr("Review")).Disabled(!w.canSubmit()).OnClick(func() { w.analyze("review", e.path) })
				}).Children(func() {
					ui.Button("").Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start), s.Gap(7), s.Padding(5), s.Hover(s.Background(s.Transparent))).Label(e.path).OnClick(click).Children(func() {
						icon := documentIcon
						if e.kind == "directory" {
							icon = folderIcon
							arrow := rightIcon
							if e.open {
								arrow = downIcon
							}
							ui.Icon(arrow).Style(s.Width(12), s.Height(12), s.TextColor(faint))
						} else {
							ui.Box().Style(s.Width(12))
						}
						ui.Icon(icon).Style(s.Width(15), s.Height(15), s.TextColor(faint), s.When(e.kind == "directory", s.TextColor(ink)))
						ui.Text(path.Base(e.path)).Style(s.FontSize(13), ellipsis).Tooltip(e.path)
					})
					ui.Text(func() string { _ = w.git.repo.Get(); return w.git.badges[e.path] }).Style(muted, s.TextColor(accent), s.Margin(0, 3))
					iconButton(tr("Insert ")+e.path, plusIcon, func() { w.insertPath(e.path) }).Style(s.Width(25), s.Height(25), muted, reveal)
				})
			}).RowStyle(s.Padding(1, 8)).Style(fill)
		})
	}, w.documentView).Limits(ui.SplitLimits{FirstMin: 104, FirstMax: 360, SecondMin: 172}).Collapsed(f.hidden).Reset(172).Style(fill)
}
