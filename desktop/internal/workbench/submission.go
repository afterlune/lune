package workbench

import (
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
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
	w.suggestions.Set(nil)
	if w.draftKey == "" {
		return
	}
	if w.input.Peek() == "" && len(w.files.Peek()) == 0 && !w.task.plan.Peek() && len(w.selection.draft.Peek()) == 0 {
		delete(w.drafts, w.draftKey)
	} else {
		w.drafts[w.draftKey] = draft{text: w.input.Peek(), files: w.files.Peek(), plan: w.task.plan.Peek(), settings: w.selection.draft.Peek()}
	}
}
func (w *Window) restoreDraft() {
	w.draftKey = w.scope + "\x00" + w.selected.Peek()
	w.reading.reset(w.draftKey)
	w.input.Set(w.drafts[w.draftKey].text)
	w.files.Set(w.drafts[w.draftKey].files)
	w.task.plan.Set(w.drafts[w.draftKey].plan)
	w.selection.draft.Set(w.drafts[w.draftKey].settings)
}

func (w *Window) busy() bool {
	v := w.view.Get()
	return v != nil && (v.State.Task.Status == "running" || v.State.Task.Status == "queued" || v.State.Task.Status == "paused" || len(v.State.Queue) > 0)
}

func (w *Window) canSubmit() bool { return w.canSubmitTo(w.selected.Get()) }

// Applying a report submits work to the source, not to the open review.
func (w *Window) canSubmitTo(id string) bool {
	if !w.ready.Get() || w.sending.Get() || w.checking.Get() || w.task.busy.Get() {
		return false
	}
	for _, r := range w.receipts.Get() {
		if r.Source == id && r.Status != "accepted" {
			return false
		}
	}
	return true
}

func (w *Window) send() { w.sendMode(false) }
func (w *Window) sendMode(steer bool) {
	if a, arg := parseAction(w.input.Peek()); a.name != "" {
		if !w.available(a) {
			w.notice.Set(tr("Command unavailable · ") + a.name)
			return
		}
		w.suggestions.Set(nil)
		w.input.Set("")
		w.run(a.name, arg)
		return
	}
	w.sendText(steer)
}
func (w *Window) sendText(steer bool) {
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
			w.notice.Set(tr("Messages with attachments are limited to 128 KiB"))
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
	changes, local := w.selection.draft.Peek(), !w.remote.Peek()
	w.sending.Set(true)
	go func() {
		var created client.Session
		err := c.Call(ctx, "session.create", client.Params{"interactive": true}, &created)
		var settingsErr error
		var reply struct{ Notice string }
		if err == nil && active.Err() == nil && len(changes) > 0 {
			settingsErr = c.Call(active, "session.setSettings", settingsRequest(created.ID, changes, local), &reply)
		}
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
			w.selection.draft.Set(nil)
			w.resumeSelection()
			if settingsErr != nil {
				w.notice.Set(tr("Message not sent · ") + settingsErr.Error())
				return
			}
			if reply.Notice != "" {
				w.notice.Set(reply.Notice)
			}
			w.task.afterJoin = run
		})
	}()
}

func (w *Window) submit(action, source string, p client.Params) {
	if w.peer == nil || !w.canSubmitTo(source) || source == "" && action != "review.start" {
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
	if ref.Action == "turn.submit" && ticket.params["mode"] == "start_if_idle" && ref.Source == w.selected.Peek() && (view == nil || (view.Session.Title == "" && len(view.Entries) == 0)) {
		title := []rune(strings.Join(strings.Fields(ticket.text), " "))
		name = string(title[:min(64, len(title))])
	}
	go func() {
		// Updating the title advances the session version. Complete that
		// write before admission so it cannot invalidate task preparation.
		if name != "" {
			_ = c.Call(ctx, "session.setTitle", client.Params{"sessionId": ref.Source, "title": name}, nil)
		}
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
				w.notice.Set(tr("No reviewable text changes"))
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
				w.notice.Set(tr("Queued separately · the current turn will not receive this message"))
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
			label := tr("Unconfirmed · nothing resent")
			switch r.Status {
			case "accepted":
				label = tr("Submission accepted")
			case "unavailable":
				label = tr("Original session unavailable")
			}
			ui.Text(label+" · "+r.Action).Style(ellipsis, s.Grow(1)).Tooltip(r.Source)
			if r.Status == "accepted" {
				ui.Button(tr("Open")).OnClick(func() { w.removeReceipt(r.ID); w.selectSession(r.SessionID) })
			} else {
				ui.Button(tr("Check")).Disabled(func() bool { return w.checking.Get() || w.sending.Get() }).OnClick(w.scanReceipts)
				if t, ok := w.retry[r.ID]; ok && r.Status == "unknown" {
					ui.Button(tr("Retry")).Disabled(func() bool { return !w.ready.Get() || w.sending.Get() || w.checking.Get() }).OnClick(func() { w.transmit(t) })
				}
			}
			iconButton(tr("Dismiss receipt"), closeIcon, func() {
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
			w.slashList()
			w.mentions()
			ui.Dynamic(func() { w.attachmentRow(w.files.Get(), true) })
			w.composerInput = ui.TextAreaBase(w.input).Lines(2, 8).Placeholder(tr("Message Lune")).OnChange(w.inputChanged).OnSubmit(w.send).OnTextKey(func(k ui.TextKey) bool {
				if w.slashKey(k) || w.mentionKey(k) {
					return true
				}
				if k.Key == ui.KeyV && k.Mods == ui.Cmd && w.importData(w.ui.Clipboard().Data(transfer.FileList, transfer.PNG)) {
					return true
				}
				if k.Key == ui.KeyEnter && k.Mods == 0 {
					if v := w.view.Peek(); w.desktop.prefs.Peek().Steer && v != nil && v.State.Task.Status == "running" && !w.task.plan.Peek() {
						w.sendMode(true)
					} else {
						w.send()
					}
					return true
				}
				return false
			})
			w.composerInput.Label(tr("Message")).Style(s.MinHeight(40), s.Padding(4, 6), s.Width(s.Fill))
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				iconButton(tr("Add attachments"), clipIcon, w.chooseFiles)
				iconButton(tr("Attach screenshot"), cameraIcon, w.screenshot)
				ui.Button(tr("Plan")).Style(flat, s.When(w.task.plan, s.Background(tint), s.TextColor(accent))).OnClick(func() { w.task.plan.Set(!w.task.plan.Peek()) })
				ui.Button("").Label(tr("Model and permissions")).Menu(w.sessionOptions).Style(flat, s.Grow(1), s.MinWidth(0), s.Justify(s.Start), s.Padding(5, 3)).Children(func() {
					ui.Text(w.selectionLabel).Style(muted, ellipsis).Tooltip(w.selectionLabel)
				})
				ui.Show(func() bool { return w.size.Get().Width >= 960 && w.panel.Get() == "" && !w.desktop.quick.Get() }, func() {
					ui.Button(w.permissionLabel).Menu(w.permissionMenu).Style(flat, muted, s.TextColor(accent))
				})
				ui.Show(func() bool { return w.status.Get() == "Disconnected" }, func() {
					ui.Button(tr("Reconnect")).OnClick(func() {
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
					ui.Button(tr("Steer")).Disabled(func() bool {
						return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0
					}).OnClick(func() { w.sendMode(true) })
				})
				ui.PrimaryButton(func() string {
					if w.sending.Get() {
						return tr("Sending…")
					}
					if w.busy() {
						return tr("Queue")
					}
					return tr("Send")
				}).
					Disabled(func() bool {
						return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0
					}).OnClick(w.send)
			})
		})
	})
}
