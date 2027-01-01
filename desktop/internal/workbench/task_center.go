package workbench

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func taskLabel(row local.Task) string {
	if row.Waiting != "" {
		return tr(row.Waiting)
	}
	return tr(row.Status)
}
func taskStats(row local.Task) string {
	var parts []string
	if row.Model != "" {
		parts = append(parts, row.Model)
	}
	if row.Measured {
		parts = append(parts, fmt.Sprintf("%d tokens", row.Tokens))
	}
	if !row.Started.IsZero() {
		end := row.Updated
		if row.Status == "running" {
			end = time.Now()
		}
		if d := end.Sub(row.Started); d > 0 {
			parts = append(parts, elapsed(d.Milliseconds()))
		}
	}
	if row.Tool != "" {
		parts = append(parts, row.Tool)
	}
	if row.Occupied {
		parts = append(parts, tr("In use"))
	}
	return strings.Join(parts, "   ·   ")
}
func (w *Window) taskCenter() {
	if w.bundle.Core == nil {
		return
	}
	w.show(tr("Task center"), 880, func() {
		ctx, cancel := context.WithCancel(w.life)
		ui.OnCleanup(cancel)
		rows := w.updates.rows
		query, filter, problem := ui.NewSignal(""), ui.NewSignal("All"), w.updates.problem
		refresh := func() {
			if ctx.Err() == nil {
				w.updateTasks(false)
			}
		}
		refresh()
		var tick func()
		tick = func() {
			if ctx.Err() == nil {
				if !w.desktop.hidden.Peek() {
					refresh()
				}
				w.ui.After(3*time.Second, tick)
			}
		}
		w.ui.After(3*time.Second, tick)
		ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
			ui.SearchField(query).Placeholder(tr("Project, session or tool")).Label(tr("Search tasks")).Style(field, s.MinWidth(0), s.Grow(1))
			iconButton(tr("Refresh"), refreshIcon, refresh)
		})
		ui.Row().Style(s.Gap(4), s.Overflow(s.ScrollX)).Children(func() {
			for _, status := range []string{"All", "running", "Waiting", "queued", "paused", "completed", "failed"} {
				ui.Button(func() string {
					count := 0
					for _, row := range rows.Get() {
						if matchesTask(row, status) {
							count++
						}
					}
					return fmt.Sprintf("%s  %d", tr(status), count)
				}).Style(flat, s.FontSize(12), s.NoShrink(true), s.When(func() bool { return filter.Get() == status }, s.TextColor(accent), s.Background(tint))).OnClick(func() { filter.Set(status) })
			}
		})
		ui.Show(func() bool { return problem.Get() != "" }, func() { ui.Text(problem).Style(muted, s.TextColor(danger), ellipsis).TooltipTruncated() })
		matches := ui.NewMemoFunc(func() []local.Task {
			var out []local.Task
			q := strings.ToLower(strings.TrimSpace(query.Get()))
			for _, row := range rows.Get() {
				if matchesTask(row, filter.Get()) && strings.Contains(strings.ToLower(strings.Join([]string{row.Workspace, row.Title, row.Model, row.Tool, row.ExecutionID}, " ")), q) {
					out = append(out, row)
				}
			}
			return out
		}, slices.Equal)
		ui.Show(func() bool { return len(matches.Get()) == 0 && problem.Get() == "" }, func() {
			ui.Text(func() string {
				if w.updates.active.Get() {
					return tr("Loading…")
				}
				return tr("No matching tasks")
			}).Style(muted)
		})
		ui.List(matches, func(row local.Task) string { return row.Workspace + "\x00" + row.SessionID + "\x00" + row.ExecutionID }, func(row local.Task, _ ui.ListRow) {
			ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Padding(11, 12), s.Gap(7), s.BorderWidth(0, 0, 1, 0), s.BorderColor(hairline)).Children(func() {
				color := quiet
				if row.Waiting != "" {
					color = warnColor
				} else if row.Status == "running" {
					color = accent
				} else if row.Status == "completed" {
					color = okColor
				} else if row.Status == "failed" {
					color = danger
				}
				ui.Box().Style(s.Width(7), s.Height(7), s.Radius(4), s.Background(color))
				ui.Column().Style(fill, s.Gap(4)).Children(func() {
					title := row.Title
					if title == "" {
						title = tr("New session")
					}
					ui.Text(w.projectLabel(row.Workspace, filepath.Base(row.Workspace))+" / "+title).Style(ellipsis, strong).Tooltip(row.Workspace)
					ui.Text(row.Updated.Local().Format("01-02 15:04")+"   "+taskStats(row)).Style(ellipsis, muted).Tooltip(row.ExecutionID)
				})
				ui.Text(taskLabel(row)).Style(muted, s.TextColor(color))
				ui.Button(tr("Open")).Style(flat).OnClick(func() { w.visitTask(row, "") })
				iconButton(tr("Trajectory"), pulseIcon, func() { w.visitTask(row, "trace") })
				if !row.Occupied {
					switch {
					case row.Waiting != "":
						ui.Button(tr("Respond")).OnClick(func() { w.visitTask(row, "respond") })
					case row.Status == "running":
						ui.Button(tr("Stop")).OnClick(func() { w.visitTask(row, "stop") })
					case row.Status == "paused":
						ui.Button(tr("Resume")).OnClick(func() { w.visitTask(row, "resume") })
					case row.Status == "queued":
						ui.Button(tr("Queue")).OnClick(func() { w.visitTask(row, "queue") })
					case row.Status == "failed":
						ui.Button(tr("Run again…")).OnClick(func() { w.visitTask(row, "rerun") })
					}
				}
			})
		}).Style(s.Height(func() float32 { return min(430, max(130, w.size.Get().Height-280)) }))
	})
}
func matchesTask(row local.Task, filter string) bool {
	if filter == "All" {
		return true
	}
	if row.Waiting != "" {
		return filter == "Waiting"
	}
	return row.Status == filter
}

// Never authorize an action with a cached dashboard row. Jump to the exact
// session and offer its current controls after the subscription is ready.
func (w *Window) visitTask(row local.Task, action string) {
	w.dismiss()
	if w.sending.Peek() || w.publishing.Peek() {
		return
	}
	if action == "" {
		link := turnLink{execution: row.ExecutionID}
		if w.target.dir == row.Workspace && w.peer != nil {
			w.locateSession(row.SessionID, link)
		} else {
			w.connect(target{dir: row.Workspace, initialSession: &row.SessionID, reveal: link})
		}
		return
	}
	run := func() {
		v := w.view.Peek()
		if v == nil || v.Session.ID != row.SessionID || !w.ready.Peek() {
			return
		}
		if action == "trace" || action == "rerun" {
			for _, m := range w.rows.Peek() {
				if m.execution != row.ExecutionID {
					continue
				}
				if action == "trace" {
					w.showTrace(m.key)
					return
				}
				if m.role == "user" && !w.busy() {
					w.transferMessage(m, true)
					return
				}
			}
			w.notice.Set(tr("This turn is no longer in retained history"))
			return
		}
		if action == "queue" {
			if slices.ContainsFunc(v.State.Queue, func(t client.QueuedTurn) bool { return t.ExecutionID == row.ExecutionID }) {
				w.queue()
				return
			}
		}
		if v.State.Task.ExecutionID == row.ExecutionID {
			if cards := w.pending(v); len(cards) > 0 {
				w.requests(cards)
				return
			}
			if v.Recovery() != nil {
				return
			}
			if action == "stop" && v.State.Task.Status == "running" || action == "resume" && v.State.Task.Status == "paused" {
				label := tr("Stop")
				method := "turn.interrupt"
				if action == "resume" {
					label = tr("Resume")
					method = "turn.recover"
				}
				w.confirm(label, row.Title+"\n"+row.ExecutionID, label, func() {
					now := w.view.Peek()
					if now != nil && w.ready.Peek() && now.Session.ID == row.SessionID && now.State.Task.ExecutionID == row.ExecutionID && now.State.Task.Status == v.State.Task.Status {
						if method == "turn.recover" {
							w.control(method, nil)
						} else {
							w.control(method, client.Params{"executionId": row.ExecutionID})
						}
					}
				})
				return
			}
		}
		w.notice.Set(tr("The task changed before the operation was accepted."))
	}
	if w.target.dir == row.Workspace && w.peer != nil {
		if w.selected.Peek() != row.SessionID {
			w.selectSession(row.SessionID)
		}
		if w.ready.Peek() {
			run()
		} else {
			w.task.afterJoin = run
		}
	} else {
		w.connect(target{dir: row.Workspace, initialSession: &row.SessionID, onSelection: run})
	}
}
