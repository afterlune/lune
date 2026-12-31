package workbench

import (
	"slices"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

type submission struct {
	ref            client.Reference
	params         client.Params
	draftKey, text string
	files          []attachment
}

func (w *Window) saveDraft() {
	w.bookmark()
	if w.draftKey == "" {
		return
	}
	if w.input.Peek() == "" && len(w.files.Peek()) == 0 && !w.task.plan.Peek() {
		delete(w.drafts, w.draftKey)
	} else {
		w.drafts[w.draftKey] = draft{text: w.input.Peek(), files: w.files.Peek(), plan: w.task.plan.Peek()}
	}
}
func (w *Window) restoreDraft() {
	w.draftKey = w.scope + "\x00" + w.selected.Peek()
	w.reading.reset(w.draftKey)
	w.input.Set(w.drafts[w.draftKey].text)
	w.files.Set(w.drafts[w.draftKey].files)
	w.task.plan.Set(w.drafts[w.draftKey].plan)
}

func (w *Window) busy() bool {
	v := w.view.Get()
	return v != nil && (v.State.Task.Status == "running" || v.State.Task.Status == "queued" || v.State.Task.Status == "paused" || len(v.State.Queue) > 0)
}

func (w *Window) canSubmit() bool {
	if !w.ready.Get() || w.sending.Get() || w.checking.Get() || w.task.busy.Get() {
		return false
	}
	id := w.selected.Get()
	for _, r := range w.receipts.Get() {
		if r.Source == id && r.Status != "accepted" {
			return false
		}
	}
	return true
}

func (w *Window) send() { w.sendMode(false) }
func (w *Window) sendMode(steer bool) {
	if !w.canSubmit() || w.peer == nil {
		return
	}
	text := w.input.Peek()
	files := w.files.Peek()
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return
	}
	mode := "start_if_idle"
	if w.busy() {
		mode = "queue_input"
	}
	if steer {
		v := w.view.Peek()
		if v == nil || v.State.Task.Status != "running" || w.task.plan.Peek() {
			return
		}
		mode = "steer_input"
	}
	params := client.Params{"input": text, "mode": mode}
	if w.task.plan.Peek() {
		params["planMode"] = true
	}
	if len(files) > 0 {
		if err := validate(files); err != nil {
			w.notice.Set(err.Error())
			return
		}
		if len(text) > 128<<10 {
			w.notice.Set("Messages with attachments are limited to 128 KiB")
			return
		}
		params["attachments"] = files
	}
	w.reading.bottom()
	w.withSession(func() { w.submit("turn.submit", w.selected.Peek(), params) })
}

func (w *Window) withSession(run func()) {
	if !w.canSubmit() || w.peer == nil {
		return
	}
	if w.selected.Peek() != "" {
		run()
		return
	}
	// Allocate the session on first send. Keep the draft until the service
	// acknowledges the turn, including across any transport failure.
	ctx, c, active := w.link, w.peer, w.session
	w.sending.Set(true)
	go func() {
		var created client.Session
		err := c.Call(ctx, "session.create", client.Params{"interactive": true}, &created)
		w.post(ctx, func() {
			w.sending.Set(false)
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			if active.Err() != nil {
				return
			}
			delete(w.drafts, w.draftKey)
			w.selected.Set(created.ID)
			w.remember(created.ID)
			w.draftKey = w.scope + "\x00" + created.ID
			w.resumeSelection()
			w.task.afterJoin = run
		})
	}()
}

func (w *Window) submit(action, source string, p client.Params) {
	if w.peer == nil || w.sending.Peek() || source == "" && action != "review.start" {
		return
	}
	if action == "turn.submit" || action == "turn.replaceHistory" {
		p["sessionId"] = source
	}
	ticket := submission{ref: client.Reference{Source: source, Action: action, ID: client.ID()}, params: p}
	if action == "turn.submit" {
		ticket.draftKey = w.draftKey
		ticket.text, _ = p["input"].(string)
		ticket.files, _ = p["attachments"].([]attachment)
	}
	w.transmit(ticket)
}

func (w *Window) transmit(ticket submission) {
	if w.peer == nil || w.sending.Peek() {
		return
	}
	w.sending.Set(true)
	w.notice.Set("")
	ctx, c, j, active := w.link, w.peer, w.journal, w.session
	ref := ticket.ref
	w.retry[ref.ID] = ticket
	view := w.view.Peek()
	name := ""
	if ref.Action == "turn.submit" && ref.Source == w.selected.Peek() && (view == nil || (view.Session.Title == "" && len(view.Entries) == 0)) {
		title := []rune(strings.Join(strings.Fields(ticket.text), " "))
		name = string(title[:min(64, len(title))])
	}
	go func() {
		rec, err := j.Submit(ctx, c, ref, ticket.params)
		w.post(ctx, func() {
			w.sending.Set(false)
			if err != nil {
				w.notice.Set(err.Error())
			}
			if rec.ID == "" {
				delete(w.retry, ref.ID)
				return
			}
			if rec.Status == "unchanged" {
				w.accept(rec)
				w.removeReceipt(rec.ID)
				w.notice.Set("No reviewable text changes")
				if err := j.Forget(ref); err != nil {
					w.notice.Set(err.Error())
				}
				return
			}
			if rec.Status != "accepted" {
				w.record(rec)
				return
			}
			w.accept(rec)
			if ref.Action == "turn.implementPlan" && active.Err() == nil {
				w.task.plan.Set(false)
			}
			if ticket.params["mode"] == "steer_input" && rec.Mode == "queue_input" {
				w.notice.Set("Queued separately · the current turn will not receive this message")
			}
			if err := j.Forget(rec.Reference); err != nil {
				w.notice.Set(err.Error())
			}
			w.removeReceipt(rec.ID)
			if active.Err() == nil {
				if rec.SessionID != "" && rec.SessionID != w.selected.Peek() {
					w.selectSession(rec.SessionID)
				} else {
					w.subscription.Refresh()
				}
			}
			w.list(false)
		})
		if name != "" && rec.Status == "accepted" {
			if c.Call(ctx, "session.setTitle", client.Params{"sessionId": ref.Source, "title": name}, nil) == nil {
				w.post(ctx, func() {
					w.list(false)
					if active.Err() == nil {
						w.subscription.Refresh()
					}
				})
			}
		}
	}()
}

func (w *Window) accept(rec client.Receipt) {
	if t, ok := w.retry[rec.ID]; ok {
		if t.draftKey != "" {
			if w.draftKey == t.draftKey && w.input.Peek() == t.text && sameFiles(w.files.Peek(), t.files) {
				w.files.Set(nil)
				w.input.Set("")

			}
			if d := w.drafts[t.draftKey]; d.text == t.text && sameFiles(d.files, t.files) {
				delete(w.drafts, t.draftKey)
			}
		}
		delete(w.retry, rec.ID)
	}
}

func (w *Window) record(rec client.Receipt) {
	w.removeReceipt(rec.ID)
	w.receipts.Set(append(w.receipts.Peek(), rec))
}
func (w *Window) removeReceipt(id string) {
	old := w.receipts.Peek()
	i := slices.IndexFunc(old, func(a client.Receipt) bool { return a.ID == id })
	if i >= 0 {
		w.receipts.Set(slices.Delete(slices.Clone(old), i, i+1))
	}
}

func (w *Window) scanReceipts() {
	if w.peer == nil || w.checking.Peek() || w.sending.Peek() {
		return
	}
	w.checking.Set(true)
	ctx, j, c := w.link, w.journal, w.peer
	go func() {
		defer w.post(ctx, func() { w.checking.Set(false) })
		refs, err := j.Pending()
		if err != nil {
			w.post(ctx, func() { w.notice.Set(err.Error()) })
		}
		for _, ref := range refs {
			if ctx.Err() != nil {
				return
			}
			rec := client.Lookup(ctx, c, ref)
			w.post(ctx, func() {
				if rec.Status == "accepted" {
					w.accept(rec)
					if err := j.Forget(ref); err != nil {
						w.notice.Set(err.Error())
					}
				}
				w.record(rec)
			})
		}
	}()
}

func (w *Window) receiptBar() {
	ui.Dynamic(func() {
		items := w.receipts.Get()
		if len(items) == 0 {
			return
		}
		r := items[0]
		ui.Row().Style(s.Padding(6, 14), s.Align(s.Center), s.Gap(8), s.Background(side)).Children(func() {
			label := "Unconfirmed · nothing resent"
			switch r.Status {
			case "accepted":
				label = "Submission accepted"
			case "unavailable":
				label = "Original session unavailable"
			}
			ui.Text(label+" · "+r.Action).Style(ellipsis, s.Grow(1)).Tooltip(r.Source)
			if r.Status == "accepted" {
				ui.Button("Open").OnClick(func() { w.removeReceipt(r.ID); w.selectSession(r.SessionID) })
			} else {
				ui.Button("Check").Disabled(func() bool { return w.checking.Get() || w.sending.Get() }).OnClick(w.scanReceipts)
				if t, ok := w.retry[r.ID]; ok && r.Status == "unknown" {
					ui.Button("Retry").Disabled(func() bool { return !w.ready.Get() || w.sending.Get() || w.checking.Get() }).OnClick(func() { w.transmit(t) })
				}
			}
			iconButton("Dismiss receipt", closeIcon, func() {
				if err := w.journal.Forget(r.Reference); err != nil {
					w.notice.Set(err.Error())
					return
				}
				delete(w.retry, r.ID)
				w.removeReceipt(r.ID)
			}).Disabled(func() bool { return w.checking.Get() || w.sending.Get() })
		})
	})
}

func (w *Window) composer() {
	w.receiptBar()
	ui.Row().Style(s.Justify(s.Center), s.Padding(18, 26)).Children(func() {
		ui.Column().Style(s.Grow(1), s.MaxWidth(820), s.MinWidth(0), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Radius(14), s.Padding(10, 12), s.Gap(6)).OnDataDrop(transfer.DropOptions{Formats: []transfer.Format{transfer.FileList, transfer.PNG}}, func(d transfer.Drop) { w.importData(d.Data) }).Children(func() {
			w.mentions()
			ui.Dynamic(func() { w.attachmentRow(w.files.Get(), true) })
			w.composerInput = ui.TextAreaBase(w.input).Lines(2, 8).Placeholder("Message Lune").OnChange(w.candidates).OnSubmit(w.send).OnTextKey(func(k ui.TextKey) bool {
				if w.mentionKey(k) {
					return true
				}
				if k.Key == ui.KeyV && k.Mods == ui.Cmd && w.importData(w.ui.Clipboard().Data(transfer.FileList, transfer.PNG)) {
					return true
				}
				if k.Key == ui.KeyEnter && k.Mods == 0 {
					w.send()
					return true
				}
				return false
			})
			w.composerInput.Label("Message").Style(s.MinHeight(40), s.Padding(4, 6), s.Width(s.Fill))
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				iconButton("Add attachments", clipIcon, w.chooseFiles)
				ui.Button("Plan").Style(flat, s.When(w.task.plan, s.Background(tint), s.TextColor(accent))).OnClick(func() { w.task.plan.Set(!w.task.plan.Peek()) })
				ui.Text(func() string {
					if v := w.view.Get(); v != nil {
						if v.State.Task.Model != "" {
							return v.State.Task.Model
						}
						return v.Session.Settings.ModelProfile
					}
					return ""
				}).Style(muted, ellipsis, s.Grow(1))
				ui.Show(func() bool { return w.status.Get() == "Disconnected" }, func() {
					ui.Button("Reconnect").OnClick(func() {
						if w.peer != nil {
							w.resumeSelection()
						} else {
							w.attach()
						}
					})
				})
				ui.Show(func() bool {
					v := w.view.Get()
					return v != nil && v.State.Task.Status == "running" && !w.task.plan.Get()
				}, func() {
					ui.Button("Steer").Disabled(func() bool {
						return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0
					}).OnClick(func() { w.sendMode(true) })
				})
				ui.PrimaryButton(func() string {
					if w.sending.Get() {
						return "Sending…"
					}
					if w.busy() {
						return "Queue"
					}
					return "Send"
				}).
					Disabled(func() bool {
						return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0
					}).OnClick(w.send)
			})
		})
	})
}
