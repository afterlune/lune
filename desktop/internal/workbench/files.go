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
	info     *ui.Signal[client.Location]
	dirs     map[string]*client.Directory
	loading  map[string]bool
	expanded map[string]bool
	filter   *ui.Signal[string]
	entries  *ui.Signal[[]treeRow]
	file     *ui.Signal[string]
	preview  *ui.Signal[*editor.State]
	version  uint64
	height   *ui.Signal[float32]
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
	return &fileTree{info: ui.NewSignal(client.Location{}),
		dirs: map[string]*client.Directory{}, loading: map[string]bool{}, expanded: map[string]bool{"": true},
		filter: ui.NewSignal(""), entries: ui.NewSignalFunc[[]treeRow](nil, slices.Equal),
		file: ui.NewSignal(""), preview: ui.NewSignal[*editor.State](nil), height: ui.NewSignal(float32(240)),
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
	go func() {
		page, err := directory(ctx, c, dir, offset)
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
			f.rebuild()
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
	if file := f.file.Peek(); file != "" {
		w.previewFile(file)
	}
}

func (w *Window) previewFile(file string) {
	f := w.tree
	f.file.Set(file)
	f.preview.Set(nil)
	request(w, w.link, func(ctx context.Context, c *client.Client) (string, error) {
		var data struct{ Text string }
		err := c.Call(ctx, "workspace.readFile", client.Params{"path": file}, &data)
		return data.Text, err
	}, func(text string) {
		if f.file.Peek() != file {
			return
		}
		f.preview.Set(readOnlyEditor(file, text))
	})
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
	f := w.tree
	ui.SplitVertical(f.height, func() {
		ui.Column().Style(fill).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Padding(5, 9), s.Gap(6)).Children(func() {
				ui.SearchField(f.filter).Placeholder(tr("Filter files")).OnChange(f.rebuild).Style(s.Grow(1), s.MinWidth(0))
				iconButton(tr("Refresh files"), refreshIcon, w.refreshFiles)
			})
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
					if !e.open && f.dirs[e.path] == nil {
						w.folder(e.path, 0)
					}
				}
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Padding(0, 6, 0, float32(min(100, 8+e.depth*16))), s.Hover(s.Background(side)),
					s.When(func() bool { return f.file.Get() == e.path }, s.Background(tint))).ContextMenu(func(m *ui.Menu) {
					m.Item(tr("Insert path")).OnClick(func() { w.insertPath(e.path) })
					m.Item(tr("Copy path")).OnClick(func() { w.ui.Clipboard().SetText(e.path) })
					m.Item(tr("Review")).Disabled(!w.canSubmit()).OnClick(func() { w.analyze("review", e.path) })
				}).Children(func() {
					ui.Button("").Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start), s.Gap(6), s.Padding(6)).Label(e.path).OnClick(click).Children(func() {
						icon := documentIcon
						if e.kind == "directory" {
							icon = folderIcon
							arrow := "›"
							if e.open {
								arrow = "⌄"
							}
							ui.Text(arrow).Style(s.Width(9))
						}
						ui.Icon(icon).Style(muted)
						ui.Text(path.Base(e.path)).Style(ellipsis).Tooltip(e.path)
					})
					iconButton(tr("Insert ")+e.path, plusIcon, func() { w.insertPath(e.path) }).Style(s.Width(25), s.Height(25), muted)
				})
			}).RowStyle(s.Padding(0)).Style(fill)
		})
	}, func() {
		ui.Column().Style(fill).Children(func() {
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 12), s.Gap(8)).Children(func() {
				ui.Text(func() string {
					loc := f.info.Get()
					if f.file.Get() == "" {
						return loc.Name
					}
					return loc.Name + " / " + f.file.Get()
				}).Style(strong, ellipsis, s.Grow(1)).Tooltip(func() string { return f.info.Get().Path })
				ui.Text(tr("read-only")).Style(muted)
			})
			ui.DynamicOn(f.preview.Get, func(st *editor.State) {
				if st == nil {
					ui.Text(tr("Select a text file to preview")).Style(muted, s.Padding(12))
					return
				}
				editor.View(st).Style(fill)
			})
		})
	}).Limits(ui.SplitLimits{FirstMin: 90, SecondMin: 110}).Reset(240).Style(fill)
}
