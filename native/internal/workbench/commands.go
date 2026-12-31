package workbench

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

var processIcon = shape("M3 5h18M3 12h12M3 19h9M17 15l4 3-4 3Z")

type processes struct {
	items        *ui.Signal[[]client.Command]
	selected     *ui.Signal[string]
	page         *ui.Signal[*client.CommandPage]
	following    *ui.Signal[bool]
	seq, readSeq uint64
}

func newProcesses() processes {
	return processes{
		items: ui.NewSignalFunc[[]client.Command](nil, nil), selected: ui.NewSignal(""),
		page: ui.NewSignal[*client.CommandPage](nil), following: ui.NewSignal(true),
	}
}
func (p *processes) reset() {
	p.items.Set(nil)
	p.selected.Set("")
	p.page.Set(nil)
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
	request(w, w.session, func(ctx context.Context, c *client.Client) ([]client.Command, error) {
		var items []client.Command
		err := c.Call(ctx, "command.list", client.Params{"sessionId": id}, &items)
		return items, err
	}, func(items []client.Command) {
		if p.seq != seq {
			return
		}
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
}

func (w *Window) readLog(target client.LogTarget) {
	p, id := &w.processes, w.selected.Peek()
	if id == "" || target.ID == "" {
		return
	}
	p.readSeq++
	seq := p.readSeq
	if p.selected.Peek() != target.ID {
		p.page.Set(nil)
	}
	p.selected.Set(target.ID)
	p.following.Set(target.Cursor == nil)
	params := client.Params{"sessionId": id, "commandId": target.ID}
	if target.Cursor == nil {
		params["tail"] = true
		params["tailLines"] = target.TailLines
	} else {
		params["cursor"] = *target.Cursor
	}
	request(w, w.session, func(ctx context.Context, c *client.Client) (*client.CommandPage, error) {
		var page client.CommandPage
		err := c.Call(ctx, "command.read", params, &page)
		return &page, err
	}, func(page *client.CommandPage) {
		if p.readSeq != seq || page.Command.ID != target.ID {
			return
		}
		if old := p.page.Peek(); old != nil {
			page.Command = mergeCommand(old.Command, page.Command)
		}
		p.page.Set(page)
		if !page.Command.Active() {
			w.loadCommands()
		}
	})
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
		iconButton(tr("Refresh commands"), refreshIcon, w.loadCommands)
		ui.Button(tr("Stop all")).Disabled(func() bool { return !slices.ContainsFunc(p.items.Get(), client.Command.Active) }).OnClick(func() { w.stopMatching("all") })
	})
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
	ui.DynamicOn(p.page.Get, func(page *client.CommandPage) {
		if page == nil {
			return
		}
		id := page.Command.ID
		if page.Command.Active() && p.following.Peek() {
			seq := p.readSeq
			ui.OnCleanup(w.ui.After(time.Second, func() {
				if p.readSeq == seq {
					w.readLog(client.LogTarget{ID: id})
				}
			}))
		}
		ui.Row().Style(s.Padding(6, 10), s.Gap(4), s.Align(s.Center)).Children(func() {
			ui.Textf("%d–%d / %d B", page.Cursor, page.Next, page.End).Style(muted, ellipsis, s.Grow(1))
			ui.Button(tr("Start")).Disabled(page.Cursor == 0).OnClick(func() { w.readLog(client.LogTarget{ID: id, Cursor: new(int64)}) })
			ui.Button(tr("Next")).Disabled(page.Next >= page.End).OnClick(func() { w.readLog(client.LogTarget{ID: id, Cursor: &page.Next}) })
			ui.Button(tr("Tail")).OnClick(func() { w.readLog(client.LogTarget{ID: id}) })
		})
		if gap := page.Gap; gap != nil {
			ui.Textf(tr("Output unavailable · %d–%d"), gap.From, gap.To).Style(muted)
		}
		if page.Error != "" {
			ui.Text(page.Error).Style(muted)
		}
		ui.ScrollView().Style(fill, s.Background(side)).Children(func() {
			ui.Text(page.Output).Selectable().Style(s.Padding(10), s.FontSize(13))
		})
	})
}
