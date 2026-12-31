package workbench

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var processIcon = shape("M3 5h18M3 12h12M3 19h9M17 15l4 3-4 3Z")

type processes struct {
	listError    *ui.Signal[string]
	items        *ui.Signal[[]client.Command]
	selected     *ui.Signal[string]
	page         *ui.Signal[*client.CommandPage]
	following    *ui.Signal[bool]
	seq, readSeq uint64
	history      []int64
	tailLines    int
	readError    *ui.Signal[string]
}

func newProcesses() processes {
	return processes{listError: ui.NewSignal(""), readError: ui.NewSignal(""),
		items: ui.NewSignalFunc[[]client.Command](nil, nil), selected: ui.NewSignal(""),
		page: ui.NewSignal[*client.CommandPage](nil), following: ui.NewSignal(true),
	}
}
func (p *processes) reset() {
	p.listError.Set("")
	p.items.Set(nil)
	p.selected.Set("")
	p.page.Set(nil)
	p.readError.Set("")
	p.history = nil
	p.tailLines = 0
	p.following.Set(true)
	p.seq++
	p.readSeq++
}

// Snapshots and stop acknowledgements can arrive in either order.
func mergeCommand(old, next client.Command) client.Command {
	if old.ID == next.ID && (!old.Active() || old.Status == "stopping" && next.Status == "running") {
		return old
	}
	return next
}

func (w *Window) loadCommands() {
	id := w.selected.Peek()
	if id == "" {
		return
	}
	p := &w.processes
	p.seq++
	seq := p.seq
	ctx, c := w.session, w.peer
	if ctx == nil || c == nil {
		return
	}
	go func() {
		var items []client.Command
		err := c.Call(ctx, "command.list", client.Params{"sessionId": id}, &items)
		w.post(ctx, func() {
			if p.seq != seq {
				return
			}
			if err != nil {
				p.listError.Set(err.Error())
				w.ui.After(3*time.Second, func() {
					if p.seq == seq && ctx.Err() == nil && w.panel.Peek() == "commands" {
						w.loadCommands()
					}
				})
				return
			}
			p.listError.Set("")
			prev := make(map[string]client.Command)
			for _, item := range p.items.Peek() {
				prev[item.ID] = item
			}
			for i, item := range items {
				if old, ok := prev[item.ID]; ok {
					items[i] = mergeCommand(old, item)
				}
			}
			p.items.Set(items)
			if p.selected.Peek() == "" && len(items) > 0 && w.panel.Peek() == "commands" {
				w.readLog(client.LogTarget{ID: items[0].ID})
			}
		})
	}()
}

func (w *Window) readLog(target client.LogTarget) {
	p := &w.processes
	p.history = nil
	p.tailLines = target.TailLines
	if p.selected.Peek() != target.ID {
		p.page.Set(nil)
	}
	p.selected.Set(target.ID)
	w.fetchLog(target)
}

func (w *Window) fetchLog(target client.LogTarget) {
	p, id, ctx, c := &w.processes, w.selected.Peek(), w.session, w.peer
	if c == nil || id == "" || target.ID == "" || ctx == nil {
		return
	}
	p.readSeq++
	seq := p.readSeq
	p.following.Set(target.Cursor == nil)
	params := client.Params{"sessionId": id, "commandId": target.ID}
	if target.Cursor == nil {
		params["tail"] = true
		params["tailLines"] = target.TailLines
	} else {
		params["cursor"] = *target.Cursor
	}
	go func() {
		var page client.CommandPage
		err := c.Call(ctx, "command.read", params, &page)
		w.post(ctx, func() {
			if p.readSeq != seq {
				return
			}
			if err != nil {
				p.readError.Set(err.Error())
				w.ui.After(3*time.Second, func() {
					if p.readSeq == seq && ctx.Err() == nil && w.panel.Peek() == "commands" {
						w.fetchLog(target)
					}
				})
				return
			}
			if page.Command.ID != target.ID || page.Command.SessionID != id {
				p.readError.Set(tr("Unexpected command response"))
				return
			}
			p.readError.Set("")
			if old := p.page.Peek(); old != nil {
				page.Command = mergeCommand(old.Command, page.Command)
			}
			items := slices.Clone(p.items.Peek())
			for i, item := range items {
				if item.ID == target.ID {
					page.Command = mergeCommand(item, page.Command)
					items[i] = page.Command
					break
				}
			}
			p.items.Set(items)
			p.page.Set(&page)
		})
	}()
}

func (w *Window) followLog() {
	p := &w.processes
	if p.following.Peek() {
		// Invalidate an outstanding tail read so it cannot move a manual selection.
		p.readSeq++
		p.following.Set(false)
		return
	}
	w.readLog(client.LogTarget{ID: p.selected.Peek(), TailLines: p.tailLines})
}

func (w *Window) refreshCommands() {
	w.loadCommands()
	p := &w.processes
	target := client.LogTarget{ID: p.selected.Peek(), TailLines: p.tailLines}
	if v := p.page.Peek(); v != nil && !p.following.Peek() {
		target.Cursor = &v.Cursor
	}
	if target.ID != "" {
		w.fetchLog(target)
	}
}

func (w *Window) logs(target string) {
	id := w.selected.Peek()
	if target == "" {
		w.openPanel("commands")
		return
	}
	request(w, w.session, func(ctx context.Context, c *client.Client) (client.LogTarget, error) {
		var resolved client.LogTarget
		err := c.Call(ctx, "command.resolve", client.Params{"sessionId": id, "target": target}, &resolved)
		return resolved, err
	}, func(result client.LogTarget) { w.readLog(result); w.openPanel("commands") })
}

func (w *Window) stopProcess(id string) {
	session := w.selected.Peek()
	request(w, w.session, func(ctx context.Context, c *client.Client) (client.Command, error) {
		var page client.CommandPage
		err := c.Call(ctx, "command.stop", client.Params{"sessionId": session, "commandId": id}, &page)
		return page.Command, err
	}, func(next client.Command) {
		p := &w.processes
		items := slices.Clone(p.items.Peek())
		for i, prev := range items {
			if prev.ID == id {
				items[i] = mergeCommand(prev, next)
			}
		}
		p.items.Set(items)
		if p.selected.Peek() == id {
			w.readLog(client.LogTarget{ID: id})
		}
		w.loadCommands()
	})
}

func (w *Window) stopMatching(target string) {
	if target == "" {
		w.openPanel("commands")
		return
	}
	w.confirm(tr("Stop commands"), tr("Stop matching commands in this session?  ")+target, tr("Stop"), func() {
		session := w.selected.Peek()
		request(w, w.session, func(ctx context.Context, c *client.Client) (string, error) {
			var reply struct{ Stopped, Failures []string }
			err := c.Call(ctx, "command.stopMatching", client.Params{"sessionId": session, "target": target}, &reply)
			return fmt.Sprintf(tr("Stopped %d  %s"), len(reply.Stopped), strings.Join(reply.Failures, "\n")), err
		}, func(text string) { w.notice.Set(text); w.loadCommands() })
	})
}

func (w *Window) commands() {
	p := &w.processes
	ui.Row().Style(s.Padding(6, 12), s.Align(s.Center)).Children(func() {
		ui.Text(tr("Session commands")).Style(strong, s.Grow(1))
		iconButton(tr("Refresh commands"), refreshIcon, w.refreshCommands)
		ui.Button(tr("Stop all")).Disabled(func() bool { return !slices.ContainsFunc(p.items.Get(), client.Command.Active) }).OnClick(func() { w.stopMatching("all") })
	})
	ui.Show(func() bool { return p.listError.Get() != "" }, func() { ui.Text(p.listError).Style(muted, s.Padding(4)) })
	ui.Show(func() bool { return len(p.items.Get()) == 0 }, func() { ui.Text(tr("No commands")).Style(muted, s.Padding(12)) })
	ui.List(p.items, func(c client.Command) string { return c.ID }, func(c client.Command, _ ui.ListRow) {
		ui.Row().Style(s.Grow(1), s.Align(s.Center), s.MinWidth(0), s.Gap(5), s.When(func() bool { return p.selected.Get() == c.ID }, s.Background(tint))).Children(func() {
			ui.Button("").Label(c.ID).Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start)).OnClick(func() { w.readLog(client.LogTarget{ID: c.ID}) }).Children(func() {
				ui.Column().Style(s.MinWidth(0), s.Grow(1), s.Gap(2)).Children(func() {
					ui.Text(c.Text).Style(ellipsis).Tooltip(c.Text)
					status := tr(c.Status)
					if c.ExitCode != nil {
						status += fmt.Sprintf(" · exit %d", *c.ExitCode)
					}
					ui.Text(status+" · "+c.ID).Style(muted, ellipsis).Tooltip(c.ID)
				})
			})
			if c.Active() {
				ui.Button(tr("Stop")).OnClick(func() { w.stopProcess(c.ID) })
			}
		})
	}).RowStyle(s.Padding(1, 10)).Style(s.Height(163))
	ui.Divider()
	ui.Show(func() bool { return p.readError.Get() != "" }, func() { ui.Text(p.readError).Style(muted, s.Padding(6)) })
	ui.DynamicOn(p.page.Get, func(page *client.CommandPage) {
		if page == nil {
			return
		}
		id := page.Command.ID
		follow := p.following.Peek()
		seq := p.readSeq
		if page.Command.Active() && follow {
			ui.OnCleanup(w.ui.After(1500*time.Millisecond, func() {
				if p.readSeq == seq && p.following.Peek() {
					w.fetchLog(client.LogTarget{ID: id, TailLines: p.tailLines})
				}
			}))
		}
		ui.Row().Style(s.Padding(6, 8), s.Gap(3), s.Align(s.Center)).Children(func() {
			ui.Button(tr("Start")).Style(flat).Disabled(page.Cursor == 0).OnClick(func() { w.readLog(client.LogTarget{ID: id, Cursor: new(int64)}) })
			ui.Button(tr("Previous")).Style(flat).Disabled(len(p.history) == 0).OnClick(func() {
				if len(p.history) == 0 {
					return
				}
				prev := p.history[len(p.history)-1]
				p.history = p.history[:len(p.history)-1]
				w.fetchLog(client.LogTarget{ID: id, Cursor: &prev})
			})
			ui.Button(tr("Next")).Style(flat).Disabled(page.Next >= page.End || page.Next <= page.Cursor).OnClick(func() {
				p.history = append(p.history, page.Cursor)
				w.fetchLog(client.LogTarget{ID: id, Cursor: &page.Next})
			})
			ui.Spacer()
			ui.Button(tr("Follow")).Style(flat, s.When(p.following, s.Background(tint))).OnClick(w.followLog)
			iconButton(tr("Copy"), copyIcon, func() { w.ui.Clipboard().SetText(page.Output) })
		})
		ui.Textf("%d–%d / %d B", page.Cursor, page.Next, page.End).Style(muted, ellipsis, s.Padding(4, 12))
		if gap := page.Gap; gap != nil {
			ui.Textf(tr("Output unavailable · %d–%d"), gap.From, gap.To).Style(muted)
		}
		if page.Truncated {
			ui.Text(tr("Captured output is incomplete.")).Style(muted)
		}
		if page.Error != "" {
			ui.Text(page.Error).Style(muted)
		}
		state := ui.NewScrollState()
		scroll := ui.ScrollView().TrackScroll(state).Style(fill, s.Background(side))
		if follow {
			scroll.FollowEnd()
			ui.Watch(func() bool { return state.MaxY()-state.Y() > 1 }, func(away, _ bool) {
				if away && p.readSeq == seq && p.following.Peek() {
					w.followLog()
				}
			})
		}
		scroll.Children(func() {
			ui.Text(page.Output).Selectable().Style(s.Padding(10), s.FontSize(13))
		})
	})
}
