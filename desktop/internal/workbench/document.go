package workbench

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	review "github.com/afterlune/lune/app/extensions/workspacereview"
	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/markdown"
)

type document struct {
	discarding                             bool
	name                                   string
	local                                  *review.Workspace
	saved                                  review.Document
	state                                  *editor.State
	dirty, busy, changed, pinned, rendered *ui.Signal[bool]
	checking, checkAgain                   bool
}

func (w *Window) newDocument(name string, ws *review.Workspace, data review.Document) *document {
	d := &document{name: name, local: ws, saved: data, state: readOnlyEditor(name, data.Text), dirty: ui.NewSignal(false), busy: ui.NewSignal(false), changed: ui.NewSignal(false), pinned: ui.NewSignal(false), rendered: ui.NewSignal(false)}
	if ws != nil {
		d.state.ReadOnly = false
		d.state.DiffBase = editor.NewBuffer(data.Text)
		d.state.Buffer.OnEdit(func(_, _ editor.Snapshot, _ []editor.Change) {
			d.dirty.Set(d.state.Buffer.Modified())
			w.recoveryChanged()
		})
	}
	return d
}
func (f *fileTree) document(name string) *document {
	for _, d := range f.docs.Peek() {
		if d.name == name {
			return d
		}
	}
	return nil
}
func (f *fileTree) show(d *document) {
	f.problem.Set("")
	f.readPending = false
	f.reading++
	if d == nil {
		f.file.Set("")
		f.preview.Set(nil)
		return
	}
	f.file.Set(d.name)
	f.preview.Set(d.state)
}
func isMarkdown(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".md" || ext == ".markdown"
}

func (w *Window) previewFile(name string) { w.openDocument(name, 0) }
func (w *Window) openDocument(name string, line int) {
	f := w.tree
	// Selecting an existing tab also invalidates a pending, slower file read.
	f.reading++
	f.readPending = false
	f.problem.Set("")
	defer w.watchFolders()
	if last := f.file.Peek(); last != "" && last != name && f.document(last) != nil {
		f.previous = last
	}
	if existing := f.document(name); existing != nil && existing.local != nil {
		// On workspace return wait for a fresh read before showing a clean buffer.
		if f.preview.Peek() == nil && !existing.busy.Peek() && !existing.dirty.Peek() {
			f.file.Set(name)
		} else {
			f.show(existing)
		}
		if line > 0 {
			existing.rendered.Set(false)
			existing.state.GoTo(editor.Pos{Line: line - 1})
		}
		w.checkDocument()
		return
	}
	ctx, peer := w.link, w.peer
	if ctx == nil || peer == nil {
		return
	}
	seq := f.reading
	f.readPending = true
	f.file.Set(name)
	f.preview.Set(nil)
	ws := peer.Workspace()
	go func() {
		var data review.Document
		var err error
		if ws != nil {
			data, err = ws.Read(name)
		} else {
			err = peer.Call(ctx, "workspace.readFile", client.Params{"path": name}, &data)
		}
		w.post(ctx, func() {
			if f.reading != seq {
				return
			}
			f.readPending = false
			if err != nil {
				f.problem.Set(tr(err.Error()))
				w.notice.Set(tr(err.Error()))
				return
			}
			if prev := f.document(name); prev != nil {
				w.replaceDocument(prev, data)
				if line > 0 {
					f.document(name).rendered.Set(false)
					f.document(name).state.GoTo(editor.Pos{Line: line - 1})
				}
				return
			}
			d := w.newDocument(name, ws, data)
			d.rendered.Set(line <= 0 && isMarkdown(name))
			f.docs.Set(append(slices.Clone(f.docs.Peek()), d))
			f.show(d)
			if line > 0 {
				d.state.GoTo(editor.Pos{Line: line - 1})
			}
		})
	}()
}

// Reload clean buffers. External changes to a dirty document are never
// merged, discarded or marked saved by a background read.
func (w *Window) checkDocument() {
	f := w.tree
	d := f.document(f.file.Peek())
	if d == nil || d.local == nil || d.busy.Peek() {
		return
	}
	if d.checking {
		// The in-flight read may already have seen the previous contents.
		d.checkAgain = true
		return
	}
	d.checking = true
	version := d.saved.Version
	go func() {
		data, err := d.local.Read(d.name)
		w.post(w.life, func() {
			d.checking = false
			again := d.checkAgain
			d.checkAgain = false
			if f.document(d.name) != d || version != d.saved.Version || d.busy.Peek() {
				return
			}
			if again && f.file.Peek() == d.name {
				defer w.checkDocument()
			}
			if f.file.Peek() == d.name && f.preview.Peek() == nil {
				defer func() {
					if f.document(d.name) == d && f.file.Peek() == d.name {
						f.show(d)
					}
				}()
			}
			if err != nil {
				d.changed.Set(true)
				w.staleReferences(d.name)
				return
			}
			if data.Version == version {
				d.changed.Set(false)
				return
			}
			if d.state.Buffer.Modified() {
				d.changed.Set(true)
				w.staleReferences(d.name)
				return
			}
			w.staleReferences(d.name)
			w.replaceDocument(d, data)
		})
	}()
}
func (w *Window) replaceDocument(d *document, data review.Document) {
	f := w.tree
	docs := slices.Clone(f.docs.Peek())
	i := slices.Index(docs, d)
	if i < 0 {
		return
	}
	next := w.newDocument(d.name, d.local, data)
	next.pinned.Set(d.pinned.Peek())
	next.rendered.Set(d.rendered.Peek())
	next.state.GoTo(d.state.CursorPos())
	docs[i] = next
	w.recoveryChanged()
	f.docs.Set(docs)
	if f.file.Peek() == d.name {
		f.show(next)
	}
}
func (w *Window) compareDocument(d *document) {
	if d.local == nil {
		return
	}
	ctx := w.link
	go func() {
		disk, err := d.local.Read(d.name)
		w.post(ctx, func() {
			if err != nil {
				w.notice.Set(tr(err.Error()))
				return
			}
			if w.tree.document(d.name) != d {
				return
			}
			w.show(tr("Compare with disk"), 940, func() {
				ui.Text(d.name).Style(strong)
				ui.Text(tr("Disk on the left · your edits on the right")).Style(muted)
				st := &editor.DiffState{Old: readOnlyEditor(d.name, disk.Text).Buffer, New: d.state.Buffer}
				editor.DiffView(st).Style(s.Height(370))
				ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
					ui.Button(tr("Keep editing")).OnClick(w.dismiss)
					ui.Button(tr("Reload from disk…")).OnClick(func() {
						w.confirm(tr("Discard unsaved edits?"), d.name, tr("Discard"), func() { w.replaceDocument(d, disk); w.checkDocument() })
					})
				})
			})
		})
	}()
}
func (w *Window) allDocuments() []*document {
	all := slices.Clone(w.tree.docs.Peek())
	for _, t := range w.studio.spaces {
		all = append(all, t.docs...)
	}
	return all
}
func hasModified(docs []*document) bool {
	return slices.ContainsFunc(docs, func(d *document) bool { return d.busy.Peek() || d.state.Buffer.Modified() })
}
func (w *Window) saveDocuments(docs []*document, done func()) {
	if len(docs) == 0 {
		if done != nil {
			done()
		}
		return
	}
	d := docs[0]
	if d.busy.Peek() {
		w.notice.Set(tr("Saving…"))
		return
	}
	if d.local == nil || !d.state.Buffer.Modified() {
		w.saveDocuments(docs[1:], done)
		return
	}
	snapshot := d.state.Buffer.Snapshot()
	doc := d.saved
	d.busy.Set(true)
	go func() {
		var b bytes.Buffer
		_, err := snapshot.WriteTo(&b)
		doc.Text = b.String()
		var saved review.Document
		if err == nil {
			saved, err = d.local.Save(w.life, d.name, doc)
		}
		w.post(w.life, func() {
			d.busy.Set(false)
			if err != nil {
				w.notice.Set(d.name + " · " + tr(err.Error()))
				if errors.Is(err, review.ErrChanged) {
					d.changed.Set(true)
					if w.tree.document(d.name) == d {
						w.compareDocument(d)
					}
				}
				return
			}
			d.saved = saved
			w.recoveryChanged()
			d.state.Buffer.MarkSavedAt(snapshot)
			d.state.DiffBase = editor.NewBuffer(saved.Text)
			d.dirty.Set(d.state.Buffer.Modified())
			d.changed.Set(false)
			w.backupEditors()
			if w.tree.document(d.name) == d {
				w.refreshGit(true)
			}
			w.saveDocuments(docs[1:], done)
		})
	}()
}
func (w *Window) beforeCloseDocs(docs []*document, done func()) {
	if !hasModified(docs) {
		done()
		return
	}
	var names []string
	for _, d := range docs {
		if d.busy.Peek() {
			w.notice.Set(tr("Saving…"))
			return
		}
		if d.state.Buffer.Modified() {
			names = append(names, d.name)
		}
	}
	w.show(tr("Save changes?"), 510, func() {
		ui.Text(strings.Join(names, "\n")).Style(muted, s.MaxLines(12))
		ui.Row().Style(s.Gap(6), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.Button(tr("Discard")).OnClick(func() { w.dismiss(); done() })
			ui.PrimaryButton(tr("Save all")).OnClick(func() {
				w.dismiss()
				w.saveDocuments(docs, func() {
					if !hasModified(docs) {
						done()
					}
				})
			})
		})
	})
}
func (w *Window) closeDocs(close []*document) {
	w.beforeCloseDocs(close, func() {
		f := w.tree
		next := slices.DeleteFunc(slices.Clone(f.docs.Peek()), func(d *document) bool { return slices.Contains(close, d) })
		f.docs.Set(next)
		space := w.tools()
		for _, d := range close {
			names := slices.DeleteFunc(space.closed, func(name string) bool { return name == d.name })
			space.closed = append([]string{d.name}, names[:min(11, len(names))]...)
		}
		w.backupEditors()
		if f.document(f.file.Peek()) == nil {
			if len(next) > 0 {
				f.show(next[len(next)-1])
				w.checkDocument()
			} else {
				f.show(nil)
			}
			w.watchFolders()
		}
	})
}
func (w *Window) documentTab(d *document) {
	f := w.tree
	ui.Row().Style(s.NoShrink(true), s.Gap(1), s.Align(s.Center), s.Radius(6), s.When(func() bool { return f.file.Get() == d.name }, s.Background(canvas), s.TextColor(accent))).ContextMenu(func(m *ui.Menu) {
		m.Item(tr("Pin")).Checked(d.pinned.Peek()).OnClick(func() { d.pinned.Set(!d.pinned.Peek()) })
		m.Item(tr("Close others")).OnClick(func() {
			w.closeDocs(slices.DeleteFunc(slices.Clone(f.docs.Peek()), func(x *document) bool { return x == d || x.pinned.Peek() }))
		})
		m.Item(tr("Close tab")).OnClick(func() { w.closeDocs([]*document{d}) })
	}).Children(func() {
		ui.Button(func() string {
			label := path.Base(d.name)
			if d.dirty.Get() {
				label = "● " + label
			}
			if d.changed.Get() {
				label = "! " + label
			}
			if d.pinned.Get() {
				label = "◆ " + label
			}
			return label
		}).Tooltip(d.name).Style(flat, s.Padding(4, 6), s.FontSize(12)).OnClick(func() { w.previewFile(d.name) })
		ui.Show(func() bool { return !d.pinned.Get() }, func() {
			iconButton(tr("Close tab")+" "+d.name, closeIcon, func() { w.closeDocs([]*document{d}) }).Style(s.Width(18), s.Height(22))
		})
	})
}
func (w *Window) documentView() {
	f := w.tree
	ui.Column().Style(fill, s.MinWidth(0)).Children(func() {
		ui.DynamicOn(f.preview.Get, func(st *editor.State) {
			d := f.document(f.file.Peek())
			if st == nil || d == nil {
				ui.Show(func() bool { return f.problem.Get() != "" }, func() {
					ui.Text(f.file).Style(strong, ellipsis, s.Padding(12))
					ui.Text(f.problem).Style(muted, s.Padding(0, 12))
					ui.Button(tr("Retry")).Style(flat, s.AlignSelf(s.Start)).OnClick(func() { w.previewFile(f.file.Peek()) })
				}, func() {
					ui.Text(func() string {
						if f.file.Get() != "" {
							return tr("Loading…")
						}
						return tr("Select a file")
					}).Style(muted, s.Padding(12))
				})
				return
			}
			ui.Row().Style(s.Align(s.Center), s.Gap(3), s.Padding(3, 7)).Children(func() {
				ui.Text(d.name).Style(muted, ellipsis, s.Grow(1)).Tooltip(d.name)
				if isMarkdown(d.name) {
					ui.Button(func() string {
						if d.rendered.Get() {
							return tr("Show source")
						}
						return tr("Preview")
					}).Style(flat, muted, s.TextColor(accent), s.Padding(4, 6)).OnClick(func() { d.rendered.Set(!d.rendered.Peek()) })
				}
				if st.ReadOnly {
					ui.Text(tr("read-only")).Style(muted)
				} else {
					ui.Button(tr("Save")).Label(tr("Save file")).Style(flat, muted).Disabled(func() bool { return !d.dirty.Get() || d.busy.Get() }).OnClick(func() { w.saveDocuments([]*document{d}, nil) })
				}
				ui.Show(func() bool {
					v := w.changes.Get()
					return v != nil && slices.ContainsFunc(v.Files, func(f client.File) bool { return f.Path == d.name })
				}, func() {
					iconButton(tr("Back to task changes"), changesIcon, func() {
						if c := w.changes.Peek(); c != nil {
							w.showTurnChanges(c.ExecutionID, d.name)
						}
					}).Style(s.Width(23))
				})
				iconButton(tr("Insert path"), plusIcon, func() { w.insertPath(d.name) }).Style(s.Width(23))
				menuIcon(tr("Editor actions"), moreIcon, func(m *ui.Menu) {
					if d.rendered.Peek() {
						m.Item(tr("Show source")).OnClick(func() { d.rendered.Set(false) })
						if !st.ReadOnly {
							m.Item(tr("Compare with disk")).OnClick(func() { w.compareDocument(d) })
						}
						return
					}
					m.Item(tr("Find")).OnClick(func() { st.Run(editor.Find) })
					m.Item(tr("Go to line")).OnClick(func() { st.Run(editor.GoToLine) })
					if !st.ReadOnly {
						m.Item(tr("Replace")).OnClick(func() { st.Run(editor.FindReplace) })
						m.Item(tr("Save all")).OnClick(func() { w.saveDocuments(f.docs.Peek(), nil) })
						m.Item(tr("Compare with disk")).OnClick(func() { w.compareDocument(d) })
					}
					m.Separator()
					w.codeActions(m, d)
				})
			})
			ui.Show(d.changed, func() {
				ui.Button(tr("File changed on disk · compare")).Style(flat, muted, s.TextColor(warnColor)).OnClick(func() { w.compareDocument(d) })
			})
			ui.Show(d.rendered, func() {
				options := w.markdownOptions()
				options.ShareSelection = false
				options.OnLink = func(dest string) bool { return w.documentLink(d.name, dest) }
				ui.ScrollView().Style(fill).Children(func() {
					ui.Column().Style(s.Padding(16), s.MinWidth(0)).Children(func() { markdown.View(st.Buffer.String(), options) })
				})
			}, func() { w.editorBody(d) })
		})
	})
}

func (w *Window) editorBody(d *document) {
	st := d.state
	editor.View(st).Style(fill).ContextMenu(func(m *ui.Menu) { w.codeActions(m, d) })
	cursor := ui.NewSignal("")
	selected := ui.NewSignal(false)
	ui.Show(selected, func() {
		ui.Row().Style(s.Gap(4), s.Align(s.Center), s.Padding(3, 6), s.Background(subtle), s.Overflow(s.ScrollX)).Children(func() {
			ui.Button(tr("Quote")).Style(flat, muted, s.TextColor(accent)).OnClick(func() {
				sel := st.Selection()
				if !sel.Empty() {
					w.codeReference(d, "", sel.Start(), sel.End())
				}
			})
			menuIcon(tr("AI actions"), sparkIcon, func(m *ui.Menu) { w.codeActions(m, d) })
		})
	})
	last := editor.Pos{Line: -1}
	var version uint64
	ending := ui.NewSignal("")
	ui.AfterFrame(func() {
		selected.Set(!st.Selection().Empty())
		pos := st.CursorPos()
		if last == pos && version == st.Buffer.Version() {
			return
		}
		last, version = pos, st.Buffer.Version()
		line := st.Buffer.Line(pos.Line)
		col := utf8.RuneCountInString(line[:min(pos.Col, len(line))])
		cursor.Set(fmt.Sprintf("%d:%d", pos.Line+1, col+1))
		eol := "LF"
		if st.Buffer.MixedLineEndings() {
			eol = tr("Mixed")
		} else if st.Buffer.LineEnding() == "\r\n" {
			eol = "CRLF"
		} else if st.Buffer.LineEnding() == "\r" {
			eol = "CR"
		}
		ending.Set(strings.TrimPrefix(path.Ext(d.name), ".") + " · UTF-8 · " + eol)
	})
	ui.Row().Style(s.Align(s.Center), s.Padding(2, 8), s.Gap(9)).Children(func() {
		ui.Text(cursor).Style(muted)
		ui.Spacer()
		ui.Text(ending).Style(muted, ellipsis)
	})
}

func (w *Window) codeActions(m *ui.Menu, d *document) {
	sel := d.state.Selection()
	b := d.state.Buffer
	if !sel.Empty() {
		m.Item(tr("Copy")).OnClick(func() { w.ui.Clipboard().SetText(b.Slice(sel.Start(), sel.End())) })
	}
	m.Item(tr("Insert path")).OnClick(func() { w.insertPath(d.name) })
	m.Item(tr("Add file contents")).OnClick(func() { w.codeReference(d, d.name, 0, d.state.Buffer.Len()) })
	for i, action := range []string{"Quote", "Explain selection", "Find problems", "Refactor selection", "Generate tests", "Review selection"} {
		m.Item(tr(action)).Disabled(sel.Empty() || !w.canSubmit()).OnClick(func() {
			start, end := sel.Start(), sel.End()
			if end > b.Len() {
				return
			}
			title := fmt.Sprintf("%s:%d-%d", d.name, b.Pos(start).Line+1, b.Pos(max(start, end-1)).Line+1)
			if i != 0 {
				title = tr(action) + " · " + title
			}
			w.codeReference(d, title, start, end)
		})
	}
}
func (w *Window) fileShortcuts() {
	f := w.tree
	active := func() *document {
		if w.dialog.Peek() != nil || !w.panelVisible("files") || w.desktop.quick.Peek() {
			return nil
		}
		if sh := w.activeShell.Peek(); sh != nil && sh.view.Valid() && sh.focused {
			return nil
		}
		return f.document(f.file.Peek())
	}
	ui.Shortcut(ui.Cmd, ui.KeyS, func() {
		if d := active(); d != nil {
			w.saveDocuments([]*document{d}, nil)
		}
	})
	ui.Shortcut(ui.Cmd|ui.Shift, ui.KeyS, func() {
		if active() != nil {
			w.saveDocuments(f.docs.Peek(), nil)
		}
	})
	ui.Shortcut(ui.Cmd, ui.KeyW, func() {
		if d := active(); d != nil {
			w.closeDocs([]*document{d})
		}
	})
	ui.Shortcut(ui.Ctrl, ui.KeyTab, func() {
		if d := active(); d != nil {
			if f.previous != d.name && f.document(f.previous) != nil {
				w.previewFile(f.previous)
				return
			}
			docs := f.docs.Peek()
			if i := slices.Index(docs, d); i >= 0 {
				w.previewFile(docs[(i+1)%len(docs)].name)
			}
		}
	})
}
