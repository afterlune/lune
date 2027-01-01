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
		}
	case "changes":
		w.changeExecution = ""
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
		if w.activeShell.Peek() == nil {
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
		case "terminal":
			w.terminals()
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
		if all.ExecutionID != "" && all.ExecutionID != page.ExecutionID {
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
func (w *Window) loadChanges() { w.loadFileChange("") }
func (w *Window) loadFileChange(name string) {
	id, execution := w.selected.Peek(), w.changeExecution
	if id == "" {
		return
	}
	w.diffSeq++
	seq := w.diffSeq
	request(w, w.session, func(ctx context.Context, c *client.Client) (*client.Changes, error) {
		return loadTurnChanges(ctx, c, id, execution, false)
	}, func(changes *client.Changes) {
		if seq != w.diffSeq {
			return
		}
		idx := 0
		if prev, i := w.changes.Peek(), w.file.Peek(); prev != nil && i >= 0 && i < len(prev.Files) && prev.ExecutionID == changes.ExecutionID {
			idx = max(0, slices.IndexFunc(changes.Files, func(f client.File) bool { return f.Path == prev.Files[i].Path }))
		}
		if name != "" {
			idx = max(0, slices.IndexFunc(changes.Files, func(f client.File) bool { return f.Path == name }))
		}
		w.file.Set(idx)
		w.changes.Set(changes)
	})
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
				ui.Text(changes.Status+" · "+changes.ExecutionID).Style(muted, ellipsis, s.Grow(1))
			}
			iconButton(tr("Refresh changes"), refreshIcon, w.loadChanges)
		})
		ui.Text(tr("Confirmed file-tool writes only")).Style(muted, s.Padding(0, 14, 6))
		if changes != nil && changes.Unverified {
			ui.Text(tr("Other changes could not be verified.")).Style(muted, s.Padding(6, 14))
		}
		if changes == nil || len(changes.Files) == 0 {
			ui.Text(tr("No confirmed file changes")).Style(s.Padding(20), muted)
			return
		}
		if w.peer.Local() != nil {
			ui.Button(tr("Review undo…")).Label(tr("Review undo…")).Style(flat, muted, s.AlignSelf(s.Start)).Disabled(func() bool { return changes.Unverified || w.busy() || !w.ready.Get() }).OnClick(func() { w.reviewUndo(changes) })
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
			if !ok {
				ui.Text(tr("Preview unavailable · ")+file.Omitted).Style(muted, s.Padding(16))
				return
			}
			if file.Truncated {
				ui.Text(tr("Partial preview")).Style(muted, s.Padding(8, 16))
			}
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(6)).Children(func() {
				ui.Button(tr("Open file")).OnClick(func() { w.openPanel("files"); w.previewFile(file.Path) })
				ui.Spacer()
				ui.Checkbox(w.unified, tr("Unified"))
			})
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
