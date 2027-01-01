package workbench

import (
	"context"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	review "github.com/afterlune/lune/app/extensions/workspacereview"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

var gitIcon = shape("M6 3v12m12-6c0 6-12 3-12 8M9 19a3 3 0 1 1-6 0 3 3 0 0 1 6 0M21 6a3 3 0 1 1-6 0 3 3 0 0 1 6 0")

type gitPanel struct {
	repo             *ui.Signal[*review.Repository]
	selected         *ui.Signal[review.Change]
	preview          *ui.Signal[review.Preview]
	problem, message *ui.Signal[string]
	busy, tree       *ui.Signal[bool]
	history          *ui.Signal[[]review.Commit]
	commit           *ui.Signal[string]
	loading          bool
	seq              uint64
	badges           map[string]string
}

func newGitPanel() *gitPanel {
	return &gitPanel{repo: ui.NewSignal[*review.Repository](nil), selected: ui.NewSignal(review.Change{}), preview: ui.NewSignal(review.Preview{}), problem: ui.NewSignal(""), message: ui.NewSignal(""), busy: ui.NewSignal(false), tree: ui.NewSignal(false), history: ui.NewSignalFunc[[]review.Commit](nil, nil), commit: ui.NewSignal("")}
}

func (w *Window) monitorWorkspace(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if w.desktop.hidden.Peek() {
		w.ui.After(3*time.Second, func() { w.monitorWorkspace(ctx) })
		return
	}
	if (w.panelVisible("git") || w.panelVisible("files")) && (w.git.repo.Peek() != nil || w.git.problem.Peek() == "") {
		w.refreshGit(false)
	}
	if w.panelVisible("files") {
		w.checkDocument()
	}
	w.ui.After(3*time.Second, func() { w.monitorWorkspace(ctx) })
}

func (w *Window) refreshGit(force bool) {
	g, ctx, ws := w.git, w.link, w.peer.Workspace()
	if ws == nil || ctx == nil || (g.history.Peek() != nil && !force) || g.busy.Peek() || g.loading && !force {
		return
	}
	g.loading = true
	g.seq++
	seq := g.seq
	selected := g.selected.Peek()
	preview := w.panelVisible("git") && g.history.Peek() == nil
	go func() {
		r, err := ws.Status(ctx)
		var p review.Preview
		if err == nil && preview && len(r.Changes) > 0 {
			if !slices.Contains(r.Changes, selected) {
				selected = r.Changes[0]
			}
			p, err = ws.Diff(ctx, selected)
		}
		w.post(ctx, func() {
			if seq != g.seq {
				return
			}
			g.loading = false
			if err != nil {
				g.problem.Set(tr(err.Error()))
			} else if force {
				g.problem.Set("")
			}
			if r.Head == "" {
				g.badges = nil
				g.repo.Set(nil)
				g.preview.Set(review.Preview{})
				return
			}
			if old := g.repo.Peek(); old == nil || !reflect.DeepEqual(*old, r) {
				g.badges = make(map[string]string, len(r.Changes))
				for _, file := range r.Changes {
					g.badges[file.Path] += file.Status
				}
				g.repo.Set(&r)
			}
			if preview && g.history.Peek() == nil {
				g.selected.Set(p.Change)
				g.preview.Set(p)
			}
		})
	}()
}

func (w *Window) gitChange(c review.Change) {
	g := w.git
	g.selected.Set(c)
	g.preview.Set(review.Preview{})
	w.refreshGit(true)
}
func (w *Window) gitWrite(repo review.Repository, p *review.Preview, message string) {
	g, ws := w.git, w.peer.Workspace()
	if ws == nil || g.busy.Peek() {
		return
	}
	g.busy.Set(true)
	g.seq++
	g.loading = false
	g.problem.Set("")
	// A user-approved Git operation finishes once, even if the view detaches.
	go func() {
		var err error
		if p != nil {
			err = ws.ToggleStage(w.life, repo, *p)
		} else {
			err = ws.CommitStaged(w.life, repo, message)
		}
		w.post(w.life, func() {
			g.busy.Set(false)
			if w.git != g {
				return
			}
			if err != nil {
				g.problem.Set(tr(err.Error()))
			} else if p == nil {
				g.message.Set("")
				w.notice.Set(tr("Committed"))
			}
			w.refreshGit(false)
		})
	}()
}
func (w *Window) gitHistory() {
	g, ctx, ws := w.git, w.link, w.peer.Workspace()
	if ws == nil {
		return
	}
	if g.history.Peek() != nil {
		g.history.Set(nil)
		g.commit.Set("")
		g.preview.Set(review.Preview{})
		w.refreshGit(true)
		return
	}
	g.seq++
	g.loading = true
	seq := g.seq
	go func() {
		list, err := ws.History(ctx)
		w.post(ctx, func() {
			if g.seq != seq {
				return
			}
			g.loading = false
			if err != nil {
				g.problem.Set(tr(err.Error()))
				return
			}
			g.history.Set(list)
			g.preview.Set(review.Preview{})
			g.problem.Set("")
			if len(list) > 0 {
				w.gitCommit(list[0])
			}
		})
	}()
}
func (w *Window) gitCommit(c review.Commit) {
	g, ctx, ws := w.git, w.link, w.peer.Workspace()
	if ws == nil {
		return
	}
	g.commit.Set(c.ID)
	g.preview.Set(review.Preview{})
	go func() {
		diff, err := ws.CommitDiff(ctx, c.ID)
		w.post(ctx, func() {
			if g.commit.Peek() != c.ID {
				return
			}
			if err != nil {
				g.problem.Set(tr(err.Error()))
				return
			}
			g.preview.Set(review.Preview{Patch: diff})
		})
	}()
}

func (w *Window) gitView() {
	g := w.git
	ui.Row().Style(s.Height(40), s.Gap(4), s.Padding(0, 9), s.Align(s.Center)).Children(func() {
		ui.Icon(gitIcon).Style(s.Width(15), s.Height(15), s.TextColor(accent))
		ui.Text(func() string {
			if r := g.repo.Get(); r != nil {
				label := r.Branch
				if r.Upstream != "" {
					label += fmt.Sprintf("  ↑%d  ↓%d", r.Ahead, r.Behind)
				}
				return label
			}
			return "Git"
		}).Style(strong, ellipsis, s.Grow(1)).Tooltip(func() string {
			if r := g.repo.Get(); r != nil {
				return r.Upstream
			}
			return ""
		})
		iconButton(tr("Review workspace changes"), changesIcon, func() { w.analyze("review", "") }).Disabled(func() bool { return !w.canSubmit() }).Style(s.Width(26))
		iconButton(tr("Tree view"), folderIcon, func() { g.tree.Set(!g.tree.Peek()) }).Style(s.Width(26), s.When(g.tree, s.Background(tint)))
		ui.Button(func() string {
			if g.history.Get() != nil {
				return tr("Changes")
			}
			return tr("History")
		}).Style(flat, muted).OnClick(w.gitHistory).Disabled(g.busy)
		iconButton(tr("Refresh changes"), refreshIcon, func() { w.refreshGit(true) }).Style(s.Width(25))
	})
	ui.Show(func() bool { return g.problem.Get() != "" }, func() { ui.Text(g.problem).Style(muted, s.Padding(6, 12), s.TextColor(danger), s.MaxLines(3)) })
	ui.Dynamic(func() {
		history := g.history.Get()
		if history != nil {
			ui.ScrollView().Style(s.MaxHeight(176)).Children(func() {
				for _, c := range history {
					ui.Button(c.ID[:min(8, len(c.ID))]+"  "+c.Subject).Style(flat, ellipsis, s.FontSize(12), s.Justify(s.Start), s.When(func() bool { return g.commit.Get() == c.ID }, s.Background(tint))).Tooltip(c.Author + " · " + c.Date).OnClick(func() { w.gitCommit(c) })
				}
			})
			return
		}
		ui.DynamicOn(g.repo.Get, func(r *review.Repository) {
			if r == nil {
				return
			}
			if len(r.Changes) == 0 {
				ui.Text(tr("Working tree clean")).Style(muted, s.Padding(14))
				return
			}
			staged := []string{}
			conflict := false
			groups := [4][]review.Change{}
			for _, f := range r.Changes {
				i := 1
				switch {
				case f.Conflict:
					i = 0
					conflict = true
				case f.Staged:
					i = 2
					staged = append(staged, f.Path)
				case f.Status == "?":
					i = 3
				}
				groups[i] = append(groups[i], f)
			}
			w.gitChanges(groups)
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(6)).Children(func() {
				ui.TextInput(g.message).Label(tr("Commit message")).Placeholder(tr("Commit message")).Style(field, s.Grow(1), s.MinWidth(0)).Disabled(g.busy)
				ui.Button(tr("Commit…")).Disabled(func() bool {
					return g.busy.Get() || len(staged) == 0 || conflict || strings.TrimSpace(g.message.Get()) == ""
				}).OnClick(func() {
					message := g.message.Peek()
					w.show(tr("Commit staged changes"), 540, func() {
						ui.Text(r.Branch + " · " + fmt.Sprintf(tr("%d staged files"), len(staged))).Style(strong)
						ui.ScrollView().Style(s.MaxHeight(240)).Children(func() { ui.Text(strings.Join(staged, "\n")).Selectable().Style(muted) })
						ui.Text(message).Selectable().Style(s.MaxLines(6))
						ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
							ui.Button(tr("Cancel")).OnClick(w.dismiss).Focus()
							ui.PrimaryButton(tr("Commit")).OnClick(func() {
								w.dismiss()
								if w.git == g {
									w.gitWrite(*r, nil, message)
								}
							})
						})
					})
				})
			})
		})
	})
	ui.Divider()
	ui.DynamicOn(g.preview.Get, func(p review.Preview) {
		f := p.Change
		if f.Path != "" {
			ui.Row().Style(s.Gap(4), s.Padding(4, 8), s.Align(s.Center)).Children(func() {
				ui.Text(f.Path).Style(muted, ellipsis, s.Grow(1)).Tooltip(f.Path)
				if f.Status != "D" {
					iconButton(tr("Open file"), openIcon, func() { w.openPanel("files"); w.previewFile(f.Path) }).Style(s.Width(24))
				}
				iconButton(tr("Review"), changesIcon, func() { w.analyze("review", f.Path) }).Disabled(func() bool { return !w.canSubmit() }).Style(s.Width(24))
				label := "Stage"
				if f.Staged {
					label = "Unstage"
				}
				ui.Button(tr(label)).Disabled(func() bool { return f.Conflict || g.busy.Get() || g.repo.Get() == nil }).OnClick(func() {
					if r := g.repo.Peek(); r != nil {
						w.gitWrite(*r, &p, "")
					}
				})
			})
		}
		if p.Binary {
			ui.Text(tr("No text diff available")).Style(muted, s.Padding(10))
			return
		}
		if f.Status == "?" {
			ui.DynamicOn(w.unified.Get, func(unified bool) {
				st := &editor.DiffState{New: editor.NewBuffer(p.Untracked)}
				if unified {
					st.Layout = editor.DiffUnified
				}
				st.New.SetLanguage(editor.LanguageForText(f.Path, p.Untracked))
				w.renderDiff(st, f.Path)
			})
			return
		}
		if p.Patch == "" {
			return
		}
		patches, err := editor.ParsePatch(p.Patch)
		if err != nil || len(patches) == 0 {
			ui.Text(tr("No text diff available")).Style(muted, s.Padding(10))
			return
		}
		index := ui.NewSignal(0)
		if len(patches) > 1 {
			ui.Button(func() string { return patchName(patches[index.Get()]) }).Style(flat, ellipsis).Menu(func(m *ui.Menu) {
				for i, p := range patches {
					m.Item(patchName(p)).OnClick(func() { index.Set(i) })
				}
			})
		}
		ui.DynamicOn(index.Get, func(i int) {
			file := patches[i]
			if file.Binary || len(file.Hunks) == 0 {
				ui.Text(tr("No text diff available")).Style(muted, s.Padding(10))
				return
			}
			ui.DynamicOn(w.unified.Get, func(unified bool) {
				st := &editor.DiffState{}
				if unified {
					st.Layout = editor.DiffUnified
				}
				st.SetPatch(file)
				w.renderDiff(st, patchName(file))
			})
		})
	})
}
func patchName(p editor.FilePatch) string {
	if p.NewName != "" {
		return p.NewName
	}
	return p.OldName
}
func (w *Window) renderDiff(st *editor.DiffState, name string) {
	st.LineSelection = true
	current := -1
	move := func(delta int) {
		n := len(st.Hunks())
		if n == 0 {
			return
		}
		if current < 0 && delta < 0 {
			current = 0
		}
		current = (current + delta + n) % n
		st.GoToHunk(current)
	}
	ui.Row().Style(s.Align(s.Center), s.Padding(3, 10), s.Gap(6)).Children(func() {
		ui.Checkbox(w.unified, tr("Unified"))
		ui.Spacer()
		ui.Button("↑").Label(tr("Previous change")).Style(flat).OnClick(func() { move(-1) })
		ui.Button("↓").Label(tr("Next change")).Style(flat).OnClick(func() { move(1) })
		iconButton(tr("Quote"), quoteIcon, func() {
			lines, ok := st.SelectedLines()
			if !ok {
				w.notice.Set(tr("Select lines in the diff first"))
				return
			}
			b := st.New
			if lines.Side == editor.DiffOld {
				b = st.Old
			}
			if b == nil {
				return
			}
			var text []string
			for i := max(0, lines.Start); i <= lines.End && i < b.LineCount(); i++ {
				text = append(text, b.Line(i))
			}
			w.quote(name + "\n" + strings.Join(text, "\n"))
		})
	})
	editor.DiffView(st).Style(fill)
}

func (w *Window) gitChanges(groups [4][]review.Change) {
	g := w.git
	type row struct {
		key, title string
		file       review.Change
	}
	closed := ui.NewSignalFunc(map[string]bool{}, nil)
	rows := ui.NewMemoFunc(func() []row {
		var out []row
		for i, label := range []string{"Conflicts", "Unstaged", "Staged", "Untracked"} {
			files := groups[i]
			if len(files) == 0 {
				continue
			}
			out = append(out, row{key: label, title: fmt.Sprintf("%s  %d", tr(label), len(files))})
			if closed.Get()[label] {
				continue
			}
			prefix := ""
			if g.tree.Get() {
				files = slices.Clone(files)
				slices.SortStableFunc(files, func(a, b review.Change) int { return strings.Compare(path.Dir(a.Path), path.Dir(b.Path)) })
			}
			for _, file := range files {
				title := file.Path
				if g.tree.Get() {
					folder := path.Dir(file.Path)
					if prefix != folder {
						out = append(out, row{key: label + "/dir/" + folder, title: "    " + folder})
						prefix = folder
					}
					if closed.Get()[label+"/dir/"+folder] {
						continue
					}
					title = "    " + path.Base(file.Path)
				}
				if file.From != "" {
					title = file.From + " → " + title
				}
				out = append(out, row{label + "/file/" + file.Path, title, file})
			}
		}
		return out
	}, slices.Equal)
	ui.List(rows, func(r row) string { return r.key }, func(r row, _ ui.ListRow) {
		f := r.file
		if f.Path == "" {
			ui.Button("").Label(r.title).Style(flat, muted, strong, s.Grow(1), s.Justify(s.Start), s.Padding(0, 10), s.Height(25), s.Gap(5)).OnClick(func() { state := closed.Peek(); state[r.key] = !state[r.key]; closed.Set(state) }).Children(func() {
				ui.Icon(func() *ui.SVG {
					if closed.Get()[r.key] {
						return rightIcon
					}
					return downIcon
				}).Style(s.Width(11), s.Height(11))
				ui.Text(r.title).Style(ellipsis)
			})
			return
		}
		ui.Button("").Label(r.key).Style(flat, s.Grow(1), s.MinWidth(0), s.Height(28), s.Padding(0, 12), s.Gap(8), s.Justify(s.Start), s.When(func() bool { return g.selected.Get() == f }, s.Background(tint))).OnClick(func() { w.gitChange(f) }).Children(func() {
			color := accent
			if f.Status == "D" || f.Conflict {
				color = danger
			} else if f.Staged || f.Status == "?" {
				color = okColor
			}
			ui.Text(f.Status).Style(strong, s.TextColor(color), s.Width(19))
			ui.Text(r.title).Style(ellipsis, s.FontSize(12.5), s.Grow(1)).Tooltip(f.Path)
		})
	}).Style(s.Height(func() float32 { return min(182, float32(len(rows.Get())*28)) }))
}
