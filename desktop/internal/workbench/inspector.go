package workbench

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (w *Window) toggle(panel string) {
	if !w.desktop.quick.Peek() && w.panel.Peek() == panel {
		w.panel.Set("")
		return
	}
	w.openPanel(panel)
}

func (w *Window) openPanel(panel string) {
	if w.desktop.quick.Peek() {
		w.toggleQuick()
	}
	switch panel {
	case "git":
		if w.peer.Workspace() == nil {
			return
		}
		w.activateTab("git")
		w.refreshGit(true)
		return
	case "files":
		if w.peer == nil {
			return
		}
		if w.peer.Workspace() != nil && w.git.repo.Peek() == nil {
			w.refreshGit(false)
		}
		if w.tree.dirs[""] == nil && !w.tree.loading[""] {
			w.refreshFiles()
		} else if !w.panelVisible("files") {
			w.checkDocument()
		}
	case "changes":
		w.loadChanges()
	case "commands":
		w.loadCommands()
	case "terminal":
		if w.target.endpoint != "" {
			return
		}
		if w.activeShell.Peek() == nil {
			w.newShell(nil)
		}
		if current := w.activeShell.Peek(); current != nil {
			current.focusOnMount = true
		} else {
			return
		}
	}
	w.activateTab(panel)
}

var (
	botIcon   = shape("M4 7h16v13H4ZM12 7V3H9M9 12v3M15 12v3M1 12v3M23 12v3")
	plugIcon  = shape("M8 3v6m8-6v6M4 9h16M6 9v4a6 6 0 0 0 12 0V9m-6 10v3")
	pulseIcon = shape("M2 12h5l3-9 4 18 3-9h5")
)

type panelTab struct {
	id, label, capability string
	icon                  *ui.SVG
}

func panelTabs() []panelTab {
	return []panelTab{
		{"files", "Files", "workspace.files", openIcon},
		{"git", "Git", "", gitIcon},
		{"changes", "Review", "", changesIcon},
		{"agents", "Agents", "", botIcon},
		{"goal", "Goal", "goal.manage", goalIcon},
		{"commands", "Processes", "command.control", terminalIcon},
		{"terminal", "Terminal", "", monitorIcon},
		{"mcp", "MCP", "mcp.inspect", plugIcon},
		{"context", "Context", "", pulseIcon},
	}
}
func (w *Window) tabs() []panelTab {
	return slices.DeleteFunc(panelTabs(), func(t panelTab) bool {
		if t.id == "terminal" || t.id == "git" {
			return w.remote.Get()
		}
		if t.id == "goal" || t.id == "commands" {
			if w.selected.Get() == "" {
				return true
			}
		}
		return t.capability != "" && w.peer != nil && !slices.Contains(w.peer.Hello.Capabilities, t.capability)
	})
}
func (w *Window) panelMenu(m *ui.Menu) {
	for _, tab := range w.tabs() {
		m.Item(tr(tab.label)).Checked(w.panel.Peek() == tab.id).OnClick(func() { w.openPanel(tab.id) })
	}
}

func (w *Window) panelBody(panel string) {
	// A manual terminal belongs to the workspace and stays mounted when
	// synchronizing a session. Recreating it would steal IME focus.
	if panel == "terminal" {
		ui.Show(func() bool { return !w.remote.Get() && w.dir.Get() != "" }, w.terminals)
		return
	}
	ui.Dynamic(func() {
		_ = w.ready.Get()
		if !slices.ContainsFunc(w.tabs(), func(t panelTab) bool { return t.id == panel }) {
			ui.Text(tr("Not available in this session")).Style(muted, s.Padding(18))
			return
		}
		_ = w.dir.Get()
		switch panel {
		case "git":
			w.gitView()
		case "files":
			w.fileBrowser()
		case "commands":
			w.commands()
		case "changes":
			ui.Row().Style(s.Padding(8, 12), s.Gap(6), s.Align(s.Center)).Children(func() {
				ui.Text(tr("Task changes")).Style(strong, s.Grow(1))
				ui.Button(tr("Review")).Menu(w.analysisMenu).Style(s.FontSize(12))
			})
			w.diff()
		case "agents":
			w.agentList("")
		case "goal":
			ui.Column().Style(fill, s.Padding(16), s.Gap(12)).Children(func() {
				ui.Text(tr("Session goal")).Style(strong)
				ui.Show(func() bool { return w.view.Get() != nil && w.view.Get().Goal != nil }, w.goalDetails, func() {
					ui.Button(tr("Create goal")).Disabled(w.blocked).OnClick(w.goal)
				})
			})
		case "context":
			w.usageDetails()
		case "mcp":
			w.mcpPanel()
		}
	})
}

func loadTurnChanges(ctx context.Context, c client.Caller, id, execution string, summary bool) (*client.Changes, error) {
	p := client.Params{"sessionId": id, "limit": 8}
	if execution != "" {
		p["executionId"] = execution
	}
	var all client.Changes
	for {
		var page client.Changes
		if err := c.Call(ctx, "turn.changes", p, &page); err != nil {
			return nil, err
		}
		if execution != "" && execution != page.ExecutionID || all.ExecutionID != "" && all.ExecutionID != page.ExecutionID {
			return nil, errors.New(tr("task selection changed"))
		}
		all.ExecutionID, all.Status, all.Unverified = page.ExecutionID, page.Status, all.Unverified || page.Unverified
		if summary {
			for i := range page.Files {
				page.Files[i].Lines = nil
			}
		}
		all.Files = append(all.Files, page.Files...)
		if page.Next == "" {
			return &all, nil
		}
		if page.ExecutionID == "" || page.Next <= all.Next {
			return nil, errors.New(tr("invalid file changes page"))
		}
		all.Next = page.Next
		p["after"], p["executionId"] = page.Next, page.ExecutionID
	}
}
func (w *Window) showTurnChanges(execution, name string) {
	w.changeExecution = execution
	w.changes.Set(nil)
	w.activateTab("changes")
	w.loadFileChange(name)
}
func (w *Window) loadChanges() { w.loadFileChange("") }
func (w *Window) loadFileChange(name string) {
	id, execution := w.selected.Peek(), w.changeExecution
	ctx, peer := w.session, w.peer
	if id == "" || peer == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	w.diffSeq++
	seq := w.diffSeq
	w.diffBusy.Set(true)
	w.diffProblem.Set("")
	if prev := w.changes.Peek(); prev != nil && execution != "" && prev.ExecutionID != execution {
		w.changes.Set(nil)
	}
	go func() {
		changes, err := loadTurnChanges(ctx, peer, id, execution, false)
		w.post(ctx, func() {
			if seq != w.diffSeq {
				return
			}
			w.diffBusy.Set(false)
			if err != nil {
				w.diffProblem.Set(tr(err.Error()))
				w.changes.Set(nil)
				return
			}
			path := name
			if prev, i := w.changes.Peek(), w.file.Peek(); path == "" && prev != nil && i >= 0 && i < len(prev.Files) && prev.ExecutionID == changes.ExecutionID {
				path = prev.Files[i].Path
			}
			index := 0
			if path != "" {
				index = slices.IndexFunc(changes.Files, func(f client.File) bool { return f.Path == path })
				if index < 0 && name != "" {
					w.diffProblem.Set(tr("The selected file is no longer in this change set."))
				}
			}
			w.file.Set(max(0, index))
			w.changes.Set(changes)
		})
	}()
}

// Added lines refer to the new file. For a deletion use the closest retained
// context, never an old line number in the working copy.
func changeLine(lines []client.DiffLine) int {
	before := 0
	removed := false
	for _, l := range lines {
		if l.Kind == "removed" {
			removed = true
			continue
		}
		if l.NewLine <= 0 {
			continue
		}
		if removed || l.Kind == "added" {
			return l.NewLine
		}
		before = l.NewLine
	}
	if removed {
		return before
	}
	return 0
}

func (w *Window) diff() {
	ui.Dynamic(func() {
		changes := w.changes.Get()
		ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(8)).Children(func() {
			ui.Button(tr("Task")).Menu(func(menu *ui.Menu) {
				menu.Item(tr("Latest")).Checked(w.changeExecution == "").OnClick(func() { w.changeExecution = ""; w.loadChanges() })
				if v := w.view.Peek(); v != nil {
					seen := map[string]bool{}
					for _, entry := range slices.Backward(v.Entries) {
						id := entry.ExecutionID
						if id == "" || seen[id] {
							continue
						}
						seen[id] = true
						menu.Item(id).Checked(w.changeExecution == id).OnClick(func() { w.changeExecution = id; w.loadChanges() })
					}
				}
			})
			if changes != nil {
				ui.Text(tr(changes.Status)+" · "+changes.ExecutionID).Style(muted, ellipsis, s.Grow(1))
			}
			iconButton(tr("Refresh changes"), refreshIcon, w.loadChanges)
		})
		ui.Text(tr("Confirmed file-tool writes only")).Style(muted, s.Padding(0, 14, 6))
		if changes != nil && changes.Unverified {
			ui.Text(tr("Other changes could not be verified.")).Style(muted, s.Padding(6, 14))
		}
		if failure := w.diffProblem.Get(); failure != "" {
			ui.Text(failure).Style(s.TextColor(danger), s.Padding(6, 14), s.MaxLines(3)).Tooltip(failure)
		}
		if changes == nil || len(changes.Files) == 0 {
			if w.diffBusy.Get() {
				ui.Text(tr("Loading…")).Style(s.Padding(20), muted)
			} else if w.diffProblem.Get() == "" {
				ui.Text(tr("No confirmed file changes")).Style(s.Padding(20), muted)
			}
			return
		}
		if w.peer.Local() != nil {
			ui.Button(tr("Review undo…")).Label(tr("Review undo…")).Style(flat, muted, s.AlignSelf(s.Start)).Disabled(func() bool { return w.diffBusy.Get() || changes.Unverified || w.busy() || !w.ready.Get() }).OnClick(func() { w.reviewUndo(changes) })
		}
		ui.ScrollView().Style(s.MaxHeight(138)).Children(func() {
			for i, file := range changes.Files {
				ui.Button("").Label(file.Path).Style(flat, s.Justify(s.Start), s.Gap(10), s.When(func() bool { return w.file.Get() == i }, s.Background(tint))).OnClick(func() { w.file.Set(i) }).Children(func() {
					ui.Text(file.Path).Style(ellipsis, s.Grow(1)).Tooltip(file.Path)
					ui.Text(fmt.Sprintf("+%d  −%d", file.Added, file.Removed)).Style(muted)
				})
			}
		})
		ui.Dynamic(func() {
			i := w.file.Get()
			if i < 0 || i >= len(changes.Files) {
				return
			}
			file := changes.Files[i]
			p, ok := patch(file)
			if file.Omitted != "" || !ok {
				reason := tr(file.Omitted)
				if reason == "" {
					reason = tr("No complete line range was recorded")
				}
				ui.Text(tr("Preview unavailable · ")+reason).Style(muted, s.Padding(8, 16))
			}
			if file.Truncated {
				ui.Text(tr("Partial preview")).Style(muted, s.Padding(8, 16))
			}
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(6)).Children(func() {
				if file.Kind != "deleted" {
					ui.Button(tr("Open file")).OnClick(func() { w.openPanel("files"); w.openDocument(file.Path, changeLine(file.Lines)) })
				}
				if current := w.tree.document(file.Path); current != nil && current.dirty.Get() {
					ui.Text(tr("Unsaved edits")).Style(muted, s.TextColor(warnColor))
				}
				ui.Spacer()
				if ok {
					ui.Checkbox(w.unified, tr("Unified"))
				}
			})
			if !ok {
				return
			}
			ui.DynamicOn(w.unified.Get, func(unified bool) {
				state := &editor.DiffState{}
				if unified {
					state.Layout = editor.DiffUnified
				}
				state.SetPatch(p)
				editor.DiffView(state).Style(fill)
			})
		})
	})
}
