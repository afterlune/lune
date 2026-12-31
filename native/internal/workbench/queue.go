package workbench

import (
	"context"
	"fmt"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (w *Window) queue() {
	if w.view.Peek() == nil {
		return
	}
	w.show("Task queue", 560, func() {
		ui.Dynamic(func() {
			v := w.view.Get()
			if v == nil || len(v.State.Queue) == 0 {
				ui.Text("No queued tasks").Style(muted)
				return
			}
			ui.ScrollView().Style(s.MaxHeight(310)).Children(func() {
				for _, t := range v.State.Queue {
					ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Padding(4, 0)).Children(func() {
						label := t.Status
						if t.Resuming {
							label = "Resuming"
						}
						ui.Text(fmt.Sprintf("%d  ·  %s  ·  %s", t.Position, label, t.ExecutionID)).Style(ellipsis, s.Grow(1)).Tooltip(t.ExecutionID)
						if t.Status == "queued" && !t.Resuming {
							ui.Button("Edit").Disabled(w.blocked).OnClick(func() { w.editQueued(t.ExecutionID) })
							ui.Button("Cancel").Disabled(w.blocked).OnClick(func() {
								w.control("turn.cancelQueued", client.Params{"executionId": t.ExecutionID})
							})
						}
					})
				}
			})
			if ids := v.Waiting(); len(ids) > 0 {
				ui.Button("Cancel waiting inputs").Disabled(w.blocked).OnClick(func() { w.cancelWaiting(ids) })
			}
			ui.Button("Stop active and queued tasks…").Disabled(w.blocked).OnClick(func() {
				w.confirm("Stop all tasks", "Stop the current task and cancel pending work in this session?", "Stop all", func() { w.control("turn.cancelPending", nil) })
			})
		})
	})
}

func (w *Window) cancelWaiting(ids []string) {
	if len(ids) == 0 {
		w.notice.Set("No queued tasks")
		return
	}
	w.control("turn.cancelWaiting", client.Params{"executionIds": ids})
}

func (w *Window) editQueued(execution string) {
	session := w.selected.Peek()
	d := w.dialog.Peek()
	request(w, w.session, func(ctx context.Context, c *client.Client) (client.QueuedInput, error) {
		var result client.QueuedInput
		err := c.Call(ctx, "turn.queuedInput", client.Params{"sessionId": session, "executionId": execution}, &result)
		return result, err
	}, func(saved client.QueuedInput) {
		if w.dialog.Peek() != d {
			return
		}
		value, clear := ui.NewSignal(saved.Input), ui.NewSignal(false)
		w.show("Edit queued message", 560, func() {
			ui.TextArea(value).Lines(3, 8).Label("Queued message").Focus()
			if len(saved.AttachmentNames) > 0 {
				ui.Text(strings.Join(saved.AttachmentNames, ", ")).Style(muted, ellipsis)
				ui.Checkbox(clear, "Remove attachments")
			}
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				ui.Button("Cancel").OnClick(w.dismiss)
				ui.PrimaryButton("Save").Disabled(func() bool {
					return w.blocked() || strings.TrimSpace(value.Get()) == "" && (clear.Get() || len(saved.AttachmentNames) == 0)
				}).OnClick(func() {
					params := client.Params{"executionId": execution, "version": saved.Version, "input": value.Peek()}
					if clear.Peek() {
						params["attachments"] = []attachment{}
					}
					w.act("turn.replaceQueued", params, w.dismiss)
				})
			})
		})
	})
}
