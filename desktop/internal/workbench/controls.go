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

type taskControls struct {
	started    time.Time
	agents     *ui.Signal[[]activity]
	busy, plan *ui.Signal[bool]
	live       *ui.Signal[[]client.Interaction]
	liveSeq    uint64
	afterJoin  func()
	errorText  *ui.Signal[string]
	status     *ui.Signal[string]
}

func newTaskControls() taskControls {
	return taskControls{agents: ui.NewSignalFunc[[]activity](nil, nil),
		errorText: ui.NewSignal(""), busy: ui.NewSignal(false), plan: ui.NewSignal(false),
		live:   ui.NewSignalFunc[[]client.Interaction](nil, nil),
		status: ui.NewSignal(""),
	}
}

func (w *Window) blocked() bool { return !w.ready.Get() || w.task.busy.Get() || w.sending.Get() }

func (w *Window) control(method string, p client.Params) {
	w.act(method, p, nil)
}

// Every mutation is scoped to the viewed session. No action, especially an
// approval, is retried on reconnect. A refresh is also required on errors.
func (w *Window) act(method string, p client.Params, done func()) {
	ctx, c, id := w.session, w.peer, w.selected.Peek()
	if ctx == nil || ctx.Err() != nil || c == nil || id == "" || w.task.busy.Peek() || (!w.ready.Peek() && method != "turn.interrupt") {
		return
	}
	if p == nil {
		p = client.Params{}
	}
	p["sessionId"] = id
	w.task.busy.Set(true)
	w.task.errorText.Set("")
	w.notice.Set("")
	go func() {
		var reply struct{ Requested, Interrupted, Discarded *bool }
		err := c.Call(ctx, method, p, &reply)
		w.post(ctx, func() {
			w.task.busy.Set(false)
			w.subscription.Refresh()
			if method == "interaction.resolve" {
				w.loadInteractions()
			}
			if err != nil {
				w.task.errorText.Set(err.Error())
				w.notice.Set(err.Error())
				return
			}
			for _, flag := range []*bool{reply.Requested, reply.Interrupted, reply.Discarded} {
				if flag != nil && !*flag {
					w.notice.Set(tr("The task changed before the operation was accepted."))
					return
				}
			}
			if done != nil {
				done()
			}
		})
	}()
}

func (w *Window) loadInteractions() {
	c, id, ctx := w.peer, w.selected.Peek(), w.session
	if c == nil || id == "" || !slices.Contains(c.Hello.Capabilities, "mcp.inspect") {
		return
	}
	w.task.liveSeq++
	seq := w.task.liveSeq
	request(w, ctx, func(ctx context.Context, c *client.Client) ([]client.Interaction, error) {
		var items []client.Interaction
		err := c.Call(ctx, "mcp.pendingInteractions", client.Params{"sessionId": id}, &items)
		return items, err
	}, func(items []client.Interaction) {
		if seq == w.task.liveSeq {
			w.task.live.Set(items)
			w.reconcilePending()
		}
	})
}

func (w *Window) taskBar() {
	ui.Dynamic(func() {
		v := w.view.Get()
		if v == nil {
			return
		}
		task := v.State.Task
		if task.Status == "idle" && v.LastResult.Status == "failed" {
			ui.Row().Style(s.Padding(4, 16), s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text(tr("Last task failed")).Style(muted, s.Grow(1))
				ui.Button(tr("Diagnose")).Disabled(w.blocked).OnClick(func() { w.analyze("diagnosis", "") })
			})
		}
		if v.Goal != nil {
			w.goalBanner(v.Goal)
		}
		pending := w.pending(v)
		if len(pending) > 0 {
			ui.Row().Style(s.Background(tint), s.Padding(10, 20), s.Gap(10), s.Align(s.Center)).Children(func() {
				ui.Text(pending[0].title).Style(strong, ellipsis, s.Grow(1))
				if len(pending) > 1 {
					ui.Textf("+%d", len(pending)-1).Style(muted)
				}
				ui.Button(tr("Respond")).Disabled(w.blocked).OnClick(func() { w.requests(pending) })
			})
		}
		if r := v.Recovery(); r != nil {
			w.modelFailure(r)
		}
		if task.Status == "paused" && len(pending) == 0 && v.Recovery() == nil {
			ui.Row().Style(bar).Children(func() {
				ui.Text(tr("Paused at a checkpoint")).Style(ellipsis, s.Grow(1))
				ui.Button(tr("Discard")).Disabled(w.blocked).OnClick(w.discard)
				ui.PrimaryButton(tr("Resume")).Disabled(w.blocked).OnClick(func() { w.control("turn.recover", nil) })
			})
		}
		if task.Status == "running" || len(v.State.Queue) > 0 || task.Status == "queued" || task.Status == "paused" && len(pending) > 0 {
			ui.Row().Style(s.Align(s.Center), s.Padding(6, 18), s.Gap(6)).Children(func() {
				ui.Text(func() string {
					if s := w.task.status.Get(); s != "" && task.Status == "running" {
						return s
					}
					return tr(task.Status)
				}).Style(muted, ellipsis, s.Grow(1))
				if task.Status == "running" {
					w.elapsed()
				}
				ui.Button(tr("Activity")).Style(flat).OnClick(func() { w.agents("") })
				if len(v.Waiting()) > 0 {
					ui.Button(fmt.Sprintf(tr("Queue · %d"), len(v.Waiting()))).Style(flat).OnClick(w.queue)
				}
				switch task.Status {
				case "running":
					ui.Button(tr("Pause")).Disabled(w.blocked).OnClick(func() { w.control("turn.pause", client.Params{"executionId": task.ExecutionID}) })
					ui.Button(tr("Stop")).Disabled(w.task.busy).OnClick(w.stop)
				case "paused":
					if v.Recovery() == nil {
						ui.Button(tr("Discard")).Disabled(w.blocked).OnClick(w.discard)
					}
				}
			})
		}
	})
}

func (w *Window) stop() {
	v := w.view.Peek()
	if v == nil {
		return
	}
	if w.peer == nil {
		w.notice.Set(tr("Connection lost · reconnect to stop this task"))
		return
	}
	switch task := v.State.Task; task.Status {
	case "running":
		if task.ExecutionID != "" {
			w.control("turn.interrupt", client.Params{"executionId": task.ExecutionID})
		}
	case "paused":
		w.discard()
	case "queued":
		w.queue()
	}
}
func (w *Window) discard() {
	v := w.view.Peek()
	if v == nil {
		return
	}
	id := v.State.Task.ExecutionID
	w.confirm(tr("Discard paused task"), tr("This ends the suspended turn. Changes already made to files will remain."), tr("Discard"), func() {
		if current := w.view.Peek(); current != nil && current.State.Task.Status == "paused" && current.State.Task.ExecutionID == id {
			w.control("turn.discardPaused", nil)
		}
	})
}

func (w *Window) modelFailure(r *client.Recovery) {
	f := r.Failure
	now := ui.NewSignal(time.Now())
	if f.Automatic || time.Now().Before(f.ServerUntil) {
		var stop func()
		var tick func()
		tick = func() {
			next := time.Now()
			now.Set(next)
			if next.Before(f.RetryNotBefore) || next.Before(f.ServerUntil) {
				stop = w.ui.After(time.Second, tick)
			}
		}
		stop = w.ui.After(time.Second, tick)
		ui.OnCleanup(func() { stop() })
	}
	ui.Column().Style(s.Background(side), s.Padding(12, 20), s.Gap(6)).Children(func() {
		ui.Text(func() string {
			reason := strings.ReplaceAll(f.Category, "_", " ")
			state := tr("Recovery paused")
			if f.Automatic {
				d := f.RetryNotBefore.Sub(now.Get())
				if d > 0 {
					state = fmt.Sprintf(tr("Retry in %ds"), (d+time.Second-1)/time.Second)
				} else {
					state = tr("Waiting to retry")
				}
			}
			return fmt.Sprintf(tr("%s · %s · %s · attempt %d"), state, reason, f.Mode, f.Attempts)
		}).Style(strong)
		if f.Uncertain > 0 {
			ui.Text(tr("The provider may have billed the interrupted request.")).Style(muted)
		}
		ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
			ui.Button(tr("Stop")).Disabled(w.blocked).OnClick(w.discard)
			if f.Automatic {
				ui.Button(tr("Pause recovery")).Disabled(w.blocked).OnClick(func() { w.control("turn.pauseRecovery", client.Params{"executionId": r.ExecutionID}) })
			}
			ui.Spacer()
			ui.Button(tr("Retry")).Disabled(func() bool { return w.blocked() || now.Get().Before(f.ServerUntil) }).OnClick(func() { w.retryModel(r, "") })
			menuIcon(tr("Retry policy"), moreIcon, func(m *ui.Menu) {
				for _, mode := range []string{"safe", "auto", "persistent", "off"} {
					m.Item(tr(mode)).Checked(f.Mode == mode).Disabled(w.blocked() || now.Peek().Before(f.ServerUntil)).OnClick(func() { w.retryModel(r, mode) })
				}
			})
		})
	})
}

func (w *Window) retryModel(r *client.Recovery, mode string) {
	if r.ExecutionID == "" || r.CallID == "" || time.Now().Before(r.Failure.ServerUntil) {
		return
	}
	p := client.Params{"executionId": r.ExecutionID, "callId": r.CallID}
	if mode != "" {
		p["recovery"] = mode
	}
	retry := func() { w.control("turn.recover", p) }
	if mode == "persistent" {
		w.confirm(tr("Persistent recovery"), tr("Repeated requests can be billed more than once. Apply to this task?"), tr("Retry"), retry)
	} else {
		retry()
	}
}
