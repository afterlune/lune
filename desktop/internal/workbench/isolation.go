package workbench

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (w *Window) projectLabel(dir, name string) string {
	for _, row := range w.nav.isolated.Get() {
		if dir == row.Tree {
			return filepath.Base(row.Origin) + " · " + tr("Isolated") + " " + row.ID[:min(6, len(row.ID))]
		}
	}
	return name
}
func (w *Window) loadOrigin() {
	if w.bundle.Core == nil {
		return
	}
	ctx := w.link
	go func() {
		trees, err := w.bundle.Core.Isolations(ctx)
		w.post(ctx, func() {
			if err != nil {
				return
			}
			w.nav.isolated.Set(trees)
			for _, tree := range trees {
				if tree.Tree == w.target.dir {
					w.isolated.Set(tree.Origin)
					return
				}
			}
			w.isolated.Set("")
		})
	}()
}
func (w *Window) isolations() {
	if w.peer.Local() == nil || w.bundle.Core == nil || w.publishing.Peek() {
		return
	}
	ctx := w.link
	go func() {
		list, err := w.bundle.Core.Isolations(ctx)
		if err != nil {
			w.post(ctx, func() { w.notice.Set(err.Error()) })
			return
		}
		tasks, err := w.bundle.Core.Tasks(ctx)
		missing, partial := err.(local.UnavailableWorkspaces)
		w.post(ctx, func() {
			if err != nil && !partial {
				w.notice.Set(err.Error())
				return
			}
			w.nav.isolated.Set(list)
			root := w.target.dir
			for _, entry := range list {
				if entry.Tree == w.target.dir {
					root = entry.Origin
				}
			}
			w.show(tr("Execution location"), 740, func() {
				viewCtx, cancel := context.WithCancel(ctx)
				ui.OnCleanup(cancel)
				counts := ui.NewSignalFunc(map[string]int{}, nil)
				if s := w.peer.Local(); s != nil && w.target.dir == root {
					go func() {
						for _, entry := range list {
							if viewCtx.Err() != nil {
								return
							}
							if entry.Origin != root {
								continue
							}
							items, err := s.IsolationChanges(viewCtx, entry.ID)
							if err == nil {
								w.post(viewCtx, func() { n := counts.Peek(); n[entry.ID] = len(items); counts.Set(n) })
							}
						}
					}()
				}
				ui.Text(root).Style(ellipsis, strong).Tooltip(root)
				ui.Text(tr("Worktrees isolate edits only. Permissions and sandbox rules still apply. Only files saved on disk are copied.")).Style(muted)
				ui.Row().Style(style.Gap(8), style.Align(style.Center)).Children(func() {
					if root == w.target.dir {
						ui.PrimaryButton(tr("New isolated workspace")).OnClick(w.createIsolation)
					} else {
						ui.Button(tr("Return to source")).OnClick(func() { w.open(root) })
					}
					ui.Spacer()
					ui.Button(tr("Refresh")).OnClick(w.isolations)
				})
				ui.ScrollView().Style(style.MaxHeight(396)).Children(func() {
					for _, entry := range list {
						if entry.Origin != root {
							continue
						}
						count := 0
						status := ""
						var latest *local.Task
						for _, t := range tasks {
							if t.Workspace == entry.Tree {
								count++
								if status == "" {
									status = taskLabel(t)
									latest = &t
								}
							}
						}
						ui.Column().Style(style.Gap(7), style.Padding(12), style.Background(subtle), style.Radius(12), style.Margin(3, 0)).Children(func() {
							ui.Row().Style(style.Gap(6), style.Align(style.Center)).Children(func() {
								ui.Icon(gitIcon).Style(style.Width(16), style.Height(16), style.TextColor(accent))
								ui.Text(entry.ID[:10]).Style(strong).Tooltip(entry.Tree)
								ui.Text(relativeTime(entry.Created)).Style(muted)
								if entry.Tree == w.target.dir {
									ui.Text(tr("Current workspace")).Style(muted, style.TextColor(accent))
								}
								ui.Spacer()
								if slices.Contains(missing, entry.Tree) {
									ui.Text(tr("Task count unavailable")).Style(muted)
								} else {
									ui.Text(fmt.Sprintf(tr("%d tasks"), count) + "  " + status).Style(muted)
								}
							})
							ui.Row().Style(style.Align(style.Center), style.Gap(8)).Children(func() {
								if latest != nil {
									title := latest.Title
									if title == "" {
										title = tr("Open session")
									}
									ui.Button(title).Style(flat, muted, ellipsis, style.Grow(1), style.Justify(style.Start)).Tooltip(entry.Tree).OnClick(func() { w.visitTask(*latest, "") })
								} else {
									ui.Text(entry.Tree).Style(muted, ellipsis, style.Grow(1)).Tooltip(entry.Tree)
								}
								ui.Text(func() string {
									if n, ok := counts.Get()[entry.ID]; ok {
										return fmt.Sprintf(tr("%d changed files"), n)
									}
									return ""
								}).Style(muted)
							})
							ui.Row().Style(style.Align(style.Center), style.Gap(6)).Children(func() {
								if entry.Tree != w.target.dir {
									ui.Button(tr("Open")).OnClick(func() { w.open(entry.Tree) })
									ui.Button(tr("Start here")).OnClick(func() { w.isolatedDraft(entry) })
								}
								ui.Button(tr("Compare & apply")).OnClick(func() {
									if root != w.target.dir {
										w.connect(target{dir: root, onSelection: func() { w.compareIsolation(entry) }})
									} else {
										w.compareIsolation(entry)
									}
								})
								ui.Spacer()
								if root == w.target.dir {
									ui.Button(tr("Delete…")).Style(flat, style.TextColor(danger)).OnClick(func() { w.discardIsolation(entry) })
								}
							})
						})
					}
				})
			})
		})
	}()
}
func (w *Window) createIsolation() {
	s, ctx := w.peer.Local(), w.link
	if s == nil || w.publishing.Peek() {
		return
	}
	if hasModified(w.tree.docs.Peek()) {
		w.notice.Set(tr("Save local edits before creating a worktree"))
		w.dismiss()
		return
	}
	w.publishing.Set(true)
	w.show(tr("New isolated workspace"), 490, func() { ui.Text(tr("Preparing working files…")).Style(muted) })
	go func() {
		tree, err := s.CreateIsolation(ctx)
		w.post(w.life, func() {
			w.publishing.Set(false)
			if ctx.Err() != nil {
				return
			}
			w.dismiss()
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			w.isolatedDraft(tree)
		})
	}()
}
func (w *Window) isolatedDraft(tree local.Isolation) {
	text, files, plan := w.input.Peek(), slices.Clone(w.files.Peek()), w.task.plan.Peek()
	refs := slices.Clone(w.refs.Peek())
	fresh := ""
	w.connect(target{dir: tree.Tree, initialSession: &fresh, onSelection: func() {
		w.isolated.Set(tree.Origin)
		if w.input.Peek() != "" || len(w.files.Peek()) > 0 || len(w.refs.Peek()) > 0 {
			w.notice.Set(tr("Existing draft kept"))
			return
		}
		w.input.Set(text)
		w.files.Set(files)
		for i := range refs {
			if refs[i].Path != "" {
				refs[i].Stale = true
			}
		}
		w.refs.Set(refs)
		w.task.plan.Set(plan)
	}})
}
func (w *Window) discardIsolation(tree local.Isolation) {
	if t := w.studio.spaces[tree.Tree]; w.target.dir == tree.Tree || t != nil && (len(t.shells) > 0 || hasModified(t.docs)) {
		w.dismiss()
		w.notice.Set(tr("Close the isolated workspace before deleting"))
		return
	}
	w.prompt(tr("Delete isolated workspace"), tr("Permanently delete the worktree, including ignored and untracked files. Enter the full ID to confirm.")+"\n"+tree.Tree+"\n"+tree.ID, "", tr("Delete"), func(value string) {
		if tree.ID != value {
			w.notice.Set(tr("Confirmation did not match"))
			return
		}
		s, ctx := w.peer.Local(), w.link
		if s == nil || w.publishing.Peek() {
			return
		}
		w.publishing.Set(true)
		go func() {
			err := s.DiscardIsolation(ctx, tree.ID, value)
			w.post(w.life, func() {
				w.publishing.Set(false)
				if err != nil {
					w.notice.Set(err.Error())
					return
				}
				w.releaseTools(tree.Tree)
				w.loadSpaces(false)
				w.isolations()
			})
		}()
	})
}
func (w *Window) compareIsolation(tree local.Isolation) {
	s, ctx := w.peer.Local(), w.link
	if tree.Origin != w.target.dir || s == nil {
		return
	}
	w.show(tr("Compare & apply"), 500, func() { ui.Text(tr("Comparing working files…")).Style(muted) })
	pending := w.dialog.Peek()
	go func() {
		rows, err := s.IsolationChanges(ctx, tree.ID)
		w.post(ctx, func() {
			if w.dialog.Peek() != pending {
				return
			}
			if err != nil {
				w.dismiss()
				w.notice.Set(err.Error())
				return
			}
			w.reviewFiles(reviewSet{tree: tree, rows: rows})
		})
	}()
}

type reviewSet struct {
	tree               local.Isolation
	session, execution string
	rows               []local.FileReview
}

func (w *Window) reviewUndo(v *client.Changes) {
	if v == nil || v.Unverified || w.peer.Local() == nil || w.busy() || !w.ready.Peek() {
		return
	}
	set := reviewSet{session: w.selected.Peek(), execution: v.ExecutionID}
	for _, f := range v.Files {
		item := local.FileReview{Path: f.Path, Kind: "restore", Added: f.Removed, Removed: f.Added}
		if f.Kind != "modified" || f.Omitted != "" || f.Truncated {
			item.Reason = "No verified original content"
		}
		set.rows = append(set.rows, item)
	}
	w.reviewFiles(set)
}

func (w *Window) hasEdits(dir, name string) bool {
	docs := w.tree.docs.Peek()
	if dir != w.target.dir {
		t := w.studio.spaces[dir]
		if t == nil {
			return false
		}
		docs = t.docs
	}
	for _, d := range docs {
		if d.name == name || strings.EqualFold(filepath.Clean(d.name), filepath.Clean(name)) {
			if d.busy.Peek() || d.state.Buffer.Modified() {
				return true
			}
		}
	}
	return false
}
func (w *Window) reviewFiles(set reviewSet) {
	origin := w.target.dir
	s := w.peer.Local()
	if s == nil {
		return
	}
	label := "Apply selected"
	if set.session != "" {
		label = "Undo selected"
	}
	w.show(tr("Review file changes"), 984, func() {
		ctx, cancel := context.WithCancel(w.link)
		ui.OnCleanup(cancel)
		picked := ui.NewSignalFunc(map[string]local.FileReview{}, nil)
		current := ui.NewSignal("")
		preview := ui.NewSignal[*local.FileReview](nil)
		notice := ui.NewSignal("")
		inspect := func(row local.FileReview) {
			current.Set(row.Path)
			preview.Set(nil)
			notice.Set(tr("Loading…"))
			if row.Reason != "" && row.Kind != "conflict" {
				notice.Set(tr(row.Reason))
				return
			}
			if w.hasEdits(origin, row.Path) || set.tree.Tree != "" && w.hasEdits(set.tree.Tree, row.Path) {
				notice.Set(tr("Unsaved changes · save or discard them first"))
				return
			}
			go func() {
				var pair local.FileReview
				var err error
				if set.session != "" {
					pair, err = s.PreviewRestore(ctx, set.session, set.execution, row.Path)
				} else {
					pair, err = s.PreviewIsolation(ctx, set.tree.ID, row)
				}
				w.post(ctx, func() {
					if row.Path != current.Peek() {
						return
					}
					if err != nil {
						notice.Set(tr("Version changed or unverifiable · skipped"))
						return
					}
					notice.Set(tr(pair.Reason))
					if pair.Kind == "conflict" {
						notice.Set(tr("Conflict · compare both versions and resolve in the source workspace"))
						if pair.Before == "" && pair.After == "" {
							notice.Set(tr("no complete text preview"))
							return
						}
					}
					preview.Set(&pair)
				})
			}()
		}
		if len(set.rows) == 0 {
			ui.Text(tr("No changes to apply")).Style(muted)
			return
		}
		if set.tree.ID != "" {
			ui.Text(set.tree.ID[:10]+"  →  "+origin).Style(muted, ellipsis)
		} else {
			ui.Text(tr("Reverse diff · chat history stays unchanged")).Style(muted)
		}
		ui.Row().Style(style.Align(style.Stretch), style.Height(func() float32 { return min(465, max(220, w.size.Get().Height-260)) }), style.Gap(10)).Children(func() {
			files := ui.NewSignalFunc(set.rows, slices.Equal)
			ui.List(files, func(v local.FileReview) string { return v.Path }, func(row local.FileReview, _ ui.ListRow) {
				ui.Button("").Label(row.Path).Style(flat, style.Grow(1), style.MinWidth(0), style.Justify(style.Start), style.Padding(9, 6), style.Gap(4), style.When(func() bool { return current.Get() == row.Path }, style.Background(tint))).OnClick(func() { inspect(row) }).Children(func() {
					ui.Text(func() string {
						if _, ok := picked.Get()[row.Path]; ok {
							return "✓"
						}
						if row.Reason != "" {
							return "!"
						}
						return " "
					}).Style(style.Width(15), style.TextColor(accent))
					ui.Text(row.Path).Style(ellipsis, style.Grow(1), style.FontSize(12.5)).Tooltip(row.Path)
					if row.Kind == "conflict" {
						ui.Text(tr("Conflict")).Style(muted, style.TextColor(warnColor))
					} else if row.Reason == "" {
						ui.Text(fmt.Sprintf("+%d −%d", row.Added, row.Removed)).Style(muted)
					}
				})
			}).Style(style.Width(254), style.Background(subtle), style.Radius(12))
			ui.Column().Style(fill, style.Gap(5)).Children(func() {
				ui.Row().Style(style.Gap(6), style.Align(style.Center)).Children(func() {
					ui.Text(current).Style(strong, ellipsis, style.Grow(1))
					ui.Text(tr("Current → Proposed")).Style(muted)
				})
				ui.Show(func() bool { return notice.Get() != "" }, func() { ui.Text(notice).Style(muted) })
				ui.DynamicOn(preview.Get, func(v *local.FileReview) {
					if v == nil {
						return
					}
					st := &editor.DiffState{Old: readOnlyEditor(v.Path, v.Before).Buffer, New: readOnlyEditor(v.Path, v.After).Buffer}
					editor.DiffView(st).Label(tr("Change preview")).Style(fill, style.MinHeight(128))
					if v.Reason != "" || v.Kind == "conflict" {
						return
					}
					ui.Button(func() string {
						if _, ok := picked.Get()[v.Path]; ok {
							return tr("Deselect file")
						}
						return tr("Select file")
					}).OnClick(func() {
						m := picked.Peek()
						if _, ok := m[v.Path]; ok {
							delete(m, v.Path)
						} else {
							m[v.Path] = *v
						}
						picked.Set(m)
					})
				})
			})
		})
		inspect(set.rows[0])
		ui.Row().Style(style.Align(style.Center), style.Gap(8)).Children(func() {
			ui.Text(func() string { return fmt.Sprintf(tr("%d selected"), len(picked.Get())) }).Style(muted)
			ui.Spacer()
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr(label)).Disabled(func() bool { return len(picked.Get()) == 0 || w.publishing.Get() }).OnClick(func() {
				var todo []local.FileReview
				for _, r := range set.rows {
					if item, ok := picked.Peek()[r.Path]; ok {
						todo = append(todo, item)
					}
				}
				w.confirm(tr(label), fmt.Sprintf(tr("Recheck and write %d files individually? Conflicts will be skipped."), len(todo)), tr(label), func() {
					if w.peer.Local() != s || w.target.dir != origin || set.session != "" && w.selected.Peek() != set.session {
						return
					}
					w.applyFiles(set, todo, s)
				})
			})
		})
	})
}
func (w *Window) applyFiles(set reviewSet, todo []local.FileReview, s *local.Session) {
	if w.publishing.Peek() {
		return
	}
	w.publishing.Set(true)
	w.show(tr("Review file changes"), 470, func() { ui.Text(tr("Checking file versions…")) })
	var reports []string
	var next func()
	next = func() {
		if len(todo) == 0 {
			w.publishing.Set(false)
			w.refreshGit(true)
			if w.panelVisible("files") {
				w.refreshFiles()
			}
			if w.panelVisible("changes") {
				w.loadChanges()
			}
			w.show(tr("Results"), 640, func() {
				ui.ScrollView().Style(style.MaxHeight(360)).Children(func() { ui.Text(strings.Join(reports, "\n")).Selectable() })
				ui.Button(tr("Close")).OnClick(w.dismiss)
			})
			return
		}
		item := todo[0]
		todo = todo[1:]
		if w.hasEdits(w.target.dir, item.Path) || set.tree.Tree != "" && w.hasEdits(set.tree.Tree, item.Path) {
			reports = append(reports, item.Path+" · "+tr("Unsaved changes · skipped"))
			w.ui.Post(next)
			return
		}
		go func() {
			var err error
			if set.session != "" {
				err = s.Restore(w.life, set.session, set.execution, item)
			} else {
				err = s.ApplyIsolation(w.life, set.tree.ID, item)
			}
			w.post(w.life, func() {
				status := tr("Done")
				if err != nil {
					status = tr("Skipped") + " · " + err.Error()
				}
				reports = append(reports, item.Path+" · "+status)
				next()
			})
		}()
	}
	next()
}
