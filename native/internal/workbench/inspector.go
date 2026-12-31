package workbench

import (
	"context"
	"fmt"
	"slices"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (w *Window) toggle(panel string) {
	if w.panel.Peek() == panel {
		w.panel.Set("")
		return
	}
	w.openPanel(panel)
}

func (w *Window) openPanel(panel string) {
	switch panel {
	case "files":
		if w.tree.dirs[""] == nil {
			w.folder("", 0)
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
	w.panel.Set(panel)
}

func (w *Window) inspector() {
	ui.Column().Style(fill).Children(func() {
		ui.Row().Style(bar).Children(func() {
			ui.Text(func() string {
				switch w.panel.Get() {
				case "terminal":
					return "Terminal"
				case "files":
					return "Files"
				case "commands":
					return "Commands"
				default:
					return "Changes"
				}
			}).Style(strong)
			ui.Spacer()
			iconButton("Files", folderIcon, func() { w.openPanel("files") })
			iconButton("Task changes", changesIcon, func() { w.openPanel("changes") })
			iconButton("Commands", processIcon, func() { w.openPanel("commands") })
			ui.Show(func() bool { return !w.remote.Get() }, func() { iconButton("Shells", terminalIcon, func() { w.openPanel("terminal") }) })
			iconButton("Hide panel", closeIcon, func() { w.panel.Set("") })
		})
		ui.Divider()
		ui.DynamicOn(w.panel.Get, func(panel string) {
			switch panel {
			case "files":
				w.fileBrowser()
			case "terminal":
				w.terminals()
			case "changes":
				w.diff()
			case "commands":
				w.commands()
			}
		})
	})
}

func (w *Window) loadChanges() {
	id, execution := w.selected.Peek(), w.changeExecution
	if id == "" {
		return
	}
	w.diffSeq++
	seq := w.diffSeq
	request(w, w.session, func(ctx context.Context, c *client.Client) (*client.Changes, error) {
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
				return nil, fmt.Errorf("task selection changed")
			}
			all.ExecutionID, all.Status, all.Unverified = page.ExecutionID, page.Status, all.Unverified || page.Unverified
			all.Files = append(all.Files, page.Files...)
			if page.Next == "" {
				return &all, nil
			}
			if page.ExecutionID == "" || page.Next <= all.Next {
				return nil, fmt.Errorf("invalid file changes page")
			}
			all.Next = page.Next
			p["after"], p["executionId"] = page.Next, page.ExecutionID
		}
	}, func(changes *client.Changes) {
		if seq != w.diffSeq {
			return
		}
		idx := 0
		if prev, i := w.changes.Peek(), w.file.Peek(); prev != nil && i >= 0 && i < len(prev.Files) && prev.ExecutionID == changes.ExecutionID {
			idx = max(0, slices.IndexFunc(changes.Files, func(f client.File) bool { return f.Path == prev.Files[i].Path }))
		}
		w.file.Set(idx)
		w.changes.Set(changes)
	})
}
func (w *Window) diff() {
	ui.Dynamic(func() {
		changes := w.changes.Get()
		ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(8)).Children(func() {
			ui.Button("Task").Menu(func(menu *ui.Menu) {
				menu.Item("Latest").Checked(w.changeExecution == "").OnClick(func() { w.changeExecution = ""; w.loadChanges() })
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
			iconButton("Refresh changes", refreshIcon, w.loadChanges)
		})
		ui.Text("Confirmed file-tool writes only").Style(muted, s.Padding(0, 14, 6))
		if changes != nil && changes.Unverified {
			ui.Text("Other changes could not be verified.").Style(muted, s.Padding(6, 14))
		}
		if changes == nil || len(changes.Files) == 0 {
			ui.Text("No confirmed file changes").Style(s.Padding(20), muted)
			return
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
				ui.Text("Preview unavailable · "+file.Omitted).Style(muted, s.Padding(16))
				return
			}
			if file.Truncated {
				ui.Text("Partial preview").Style(muted, s.Padding(8, 16))
			}
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 10), s.Gap(6)).Children(func() {
				ui.Button("Open file").OnClick(func() { w.openPanel("files"); w.previewFile(file.Path) })
				ui.Spacer()
				ui.Checkbox(w.unified, "Unified")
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
