package workbench

import (
	"fmt"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/afterlune/lune/desktop/internal/platform"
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
	w.backupDraft(nil)
	w.suggestions.Set(nil)
	if w.draftKey == "" {
		return
	}
	if w.input.Peek() == "" && len(w.files.Peek()) == 0 && len(w.refs.Peek()) == 0 && !w.task.plan.Peek() && len(w.selection.draft.Peek()) == 0 {
		delete(w.drafts, w.draftKey)
	} else {
		w.drafts[w.draftKey] = draft{refs: w.refs.Peek(), text: w.input.Peek(), files: w.files.Peek(), plan: w.task.plan.Peek(), settings: w.selection.draft.Peek()}
	}
}
func (w *Window) restoreDraft() {
	w.draftKey = w.scope + "\x00" + w.selected.Peek()
	w.reading.reset(w.draftKey)
	if w.private != nil {
		if _, ok := w.drafts[w.draftKey]; !ok {
			r := w.loadDraftBackup(w.draftKey)
			if r.present {
				refs := recoveredRefs(r.data.Refs)
				w.drafts[w.draftKey] = draft{text: r.data.Text, refs: refs, files: r.data.Files, plan: r.data.Plan}
				w.notice.Set(tr("Recovered draft · check before sending"))
			}
		}
	}
	w.input.Set(w.drafts[w.draftKey].text)
	w.files.Set(w.drafts[w.draftKey].files)
	w.refs.Set(w.drafts[w.draftKey].refs)
	w.task.plan.Set(w.drafts[w.draftKey].plan)
	w.selection.draft.Set(w.drafts[w.draftKey].settings)
}

func (w *Window) busy() bool {
	v := w.view.Get()
	return v != nil && local.TaskStatus(v.State.Task.Status).HasPendingWork(len(v.State.Queue))
}

func (w *Window) canSubmit() bool { return w.canSubmitTo(w.selected.Get()) }

// Applying a report submits work to the source, not to the open review.
func (w *Window) canSubmitTo(id string) bool {
	if w.verifying.Get() || w.publishing.Get() || !w.ready.Get() || w.sending.Get() || w.checking.Get() || w.task.busy.Get() {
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
	if len(w.refs.Peek()) > 0 {
		w.checkReferences(steer)
		return
	}
	w.sendDraft(steer)
}
func (w *Window) sendDraft(steer bool) {
	if !w.canSubmit() || w.peer == nil {
		return
	}
	text := composeText(w.input.Peek(), w.refs.Peek())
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
	plan := w.task.plan.Peek()
	if len(files) > 0 {
		if err := validate(files); err != nil {
			w.notice.Set(err.Error())
			return
		}
		if len(text) > 128<<10 {
			w.notice.Set(tr("Messages with attachments are limited to 128 KiB"))
			return
		}
	}
	w.reading.bottom()
	w.withSession(func() {
		if composeText(w.input.Peek(), w.refs.Peek()) != text || !sameFiles(w.files.Peek(), files) || w.task.plan.Peek() != plan {
			w.notice.Set(tr("Draft changed · review before sending"))
			return
		}
		w.submit("turn.submit", w.selected.Peek(), turnParams(text, mode, plan, files))
	})
}

func turnParams(text, mode string, plan bool, files []attachment) client.Params {
	p := client.Params{"input": text, "mode": mode}
	if plan {
		p["planMode"] = true
	}
	if len(files) > 0 {
		p["attachments"] = files
	}
	return p
}

// Only the encrypted snapshot bound to the exact submission can reconstruct
// an explicit retry. A reconnect or a lookup alone never submits work.
func (w *Window) recoverRetry(rec client.Receipt) {
	if rec.Status != "unknown" || rec.Action != "turn.submit" || w.private == nil {
		return
	}
	if _, ok := w.retry[rec.ID]; ok {
		return
	}
	key := w.scope + "\x00" + rec.Source
	d := w.loadDraftBackup(key).data
	if d.Submission != rec.ID || d.Key != key {
		return
	}
	switch d.Mode {
	case "start_if_idle", "queue_input", "steer_input":
	default:
		return
	}
	text := composeText(d.Text, d.Refs)
	p := turnParams(text, d.Mode, d.Plan, d.Files)
	p["sessionId"] = rec.Source
	w.retry[rec.ID] = submission{ref: rec.Reference, params: p, draftKey: key, text: text, files: d.Files}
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
	if w.private != nil && !w.backupDraft(nil) {
		return
	}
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
			oldKey := w.draftKey
			delete(w.drafts, oldKey)
			w.selected.Set(created.ID)
			w.remember(created.ID)
			w.draftKey = w.scope + "\x00" + created.ID
			if w.backupDraft(nil) {
				// Keep the previous durable copy if the new draft cannot be published.
				next := w.recoveries[w.draftKey].target
				if old := w.recoveries[oldKey]; old != nil && old.present {
					old.present = false
					old.data = storedDraft{}
					w.queueBackup(backupJob{old.target, func() (any, error) {
						if _, failed := w.writer.failures[next]; failed {
							return nil, platform.ErrVault
						}
						return nil, nil
					}})
				}
			}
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
	if w.peer == nil || w.sending.Peek() || ticket.draftKey != "" && ticket.draftKey != w.draftKey {
		return
	}
	ctx, c, j, active := w.link, w.peer, w.journal, w.session
	ref := ticket.ref
	var saved chan bool
	_, retry := w.retry[ref.ID]
	if !retry && ticket.draftKey != "" && w.private != nil {
		if !w.backupDraft(&ticket) {
			return
		}
		saved = make(chan bool, 1)
		w.afterBackup(w.recoveries[ticket.draftKey].target, func(ok bool) { saved <- ok })
	}
	w.sending.Set(true)
	w.notice.Set("")
	w.retry[ref.ID] = ticket
	view := w.view.Peek()
	name := ""
	if !retry && ref.Action == "turn.submit" && ticket.params["mode"] == "start_if_idle" && ref.Source == w.selected.Peek() && (view == nil || (view.Session.Title == "" && len(view.Entries) == 0)) {
		title := []rune(strings.Join(strings.Fields(ticket.text), " "))
		name = string(title[:min(64, len(title))])
	}
	go func() {
		if saved != nil && !<-saved {
			w.post(ctx, func() {
				delete(w.retry, ref.ID)
				w.sending.Set(false)
				w.recoveryError(platform.ErrVault)
			})
			return
		}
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
	// A crash between acknowledgement and clearing the encrypted backup
	// must leave enough information to reconcile on the next connection.
	j, ctx := w.journal, w.link
	if rec.Action == "turn.submit" && w.private != nil {
		key := w.scope + "\x00" + rec.Source
		w.forgetDraft(key, rec.ID)
		if w.draftKey == key {
			w.backupDraft(nil)
		}
		if draft := w.recoveries[key]; draft != nil && draft.target != nil {
			w.afterBackup(draft.target, func(ok bool) {
				if !ok {
					return
				}
				if err := j.Forget(rec.Reference); err != nil {
					w.post(ctx, func() { w.notice.Set(err.Error()) })
				}
			})
		}
	} else if err := j.Forget(rec.Reference); err != nil {
		w.notice.Set(err.Error())
	}
	if t, ok := w.retry[rec.ID]; ok {
		if t.draftKey != "" {
			if w.draftKey == t.draftKey && composeText(w.input.Peek(), w.refs.Peek()) == t.text && sameFiles(w.files.Peek(), t.files) {
				w.files.Set(nil)
				w.refs.Set(nil)
				w.input.Set("")
			}
			if d := w.drafts[t.draftKey]; composeText(d.text, d.refs) == t.text && sameFiles(d.files, t.files) {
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

func (w *Window) scanReceipts(refs []client.Reference) {
	if w.peer == nil || w.checking.Peek() || w.sending.Peek() {
		return
	}
	w.checking.Set(true)
	ctx, j, c := w.link, w.journal, w.peer
	go func() {
		defer w.post(ctx, func() { w.checking.Set(false) })
		if refs == nil {
			var err error
			refs, err = j.Pending()
			if err != nil {
				w.post(ctx, func() { w.notice.Set(err.Error()) })
			}
		}
		for _, ref := range refs {
			if ctx.Err() != nil {
				return
			}
			rec := client.Lookup(ctx, c, ref)
			w.post(ctx, func() {
				if rec.Status == "accepted" {
					w.accept(rec)
				} else {
					w.recoverRetry(rec)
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
				ui.Button(tr("Check")).Disabled(func() bool { return w.checking.Get() || w.sending.Get() }).OnClick(func() { w.scanReceipts(nil) })
				if r.Action == "turn.submit" && r.Source != w.selected.Get() && r.Status == "unknown" {
					ui.Button(tr("Open")).OnClick(func() { w.selectSession(r.Source) })
				} else if t, ok := w.retry[r.ID]; ok && r.Status == "unknown" && t.ref == r.Reference {
					ui.Button(tr("Retry")).Disabled(func() bool { return !w.ready.Get() || w.sending.Get() || w.checking.Get() }).OnClick(func() {
						if t.draftKey != "" && ((t.params["planMode"] == true) != w.task.plan.Peek() || w.draftKey != t.draftKey || composeText(w.input.Peek(), w.refs.Peek()) != t.text || !sameFiles(w.files.Peek(), t.files) || len(w.refs.Peek()) > 0) {
							w.confirm(tr("Retry original submission?"), t.text, tr("Retry"), func() { w.transmit(t) })
							return
						}
						w.transmit(t)
					})
				}
			}
			iconButton(tr("Dismiss receipt"), closeIcon, func() {
				if r.Status == "accepted" {
					w.removeReceipt(r.ID)
					return
				}
				link := w.link
				w.confirm(tr("Dismiss receipt"), tr("This task may have been accepted. Sending again after dismissal creates a separate submission."), tr("Dismiss receipt"), func() {
					if link.Err() != nil {
						return
					}
					if err := w.journal.Forget(r.Reference); err != nil {
						w.notice.Set(err.Error())
						return
					}
					delete(w.retry, r.ID)
					w.removeReceipt(r.ID)
				})
			}).Disabled(func() bool { return w.checking.Get() || w.sending.Get() })
		})
	})
}

func (w *Window) composer() {
	w.receiptBar()
	hasUsage := func() bool {
		v := w.view.Get()
		return !w.welcome() && v != nil && v.Session.SessionUsage.Total > 0 && !w.desktop.quick.Get() && w.size.Get().Height > 580
	}
	ui.Row().Style(s.Justify(s.Center), s.Padding(0, 20, 39, 20), s.When(w.welcome, s.Padding(20, 20, 12, 20)), s.When(hasUsage, s.Padding(0, 20))).Children(func() {
		ui.Column().Material(frosted{composerColor}).Style(s.Grow(1), s.MaxWidth(func() float32 { return w.contentWidth() + 32 }), s.MinWidth(0), composerStyle, s.Padding(10, 13.5, 9, 13.5), s.Gap(10), s.FocusWithin(s.BorderColor(heavyLine))).OnDataDrop(transfer.DropOptions{Formats: []transfer.Format{transfer.FileList, transfer.PNG}}, func(d transfer.Drop) { w.importData(d.Data) }).Children(func() {
			w.slashList()
			w.mentions()
			w.contextChips()
			ui.Dynamic(func() { w.attachmentRow(w.files.Get(), true) })
			w.composerInput = ui.TextAreaBase(w.input).Lines(2, 8).Placeholder(tr("Message Lune, / for commands, @ for files")).OnChange(w.inputChanged).OnSubmit(w.send).OnTextKey(func(k ui.TextKey) bool {
				if w.slashKey(k) || w.mentionKey(k) {
					return true
				}
				if k.Key == ui.KeyV && k.Mods == ui.Cmd && w.importData(w.ui.Clipboard().Data(transfer.FileList, transfer.PNG)) {
					return true
				}
				if k.Key == ui.KeyEnter && k.Mods == ui.Cmd && w.busy() && !w.task.plan.Peek() {
					w.sendMode(!w.desktop.prefs.Peek().Steer)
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
			w.composerInput.Label(tr("Message")).Style(s.MinHeight(48), s.PlaceholderColor(faint), s.FontSize(15), s.Padding(1, 0), s.Width(s.Fill))
			toolbar := ui.Row().Style(s.Align(s.Center), s.Gap(4), s.TextColor(secondary))
			width := toolbar.Size()
			toolbar.Children(func() {
				menuIcon(tr("Add attachments"), plusIcon, func(m *ui.Menu) {
					m.Item(tr("Add attachments")).OnClick(w.chooseFiles)
					m.Item(tr("Attach screenshot")).OnClick(w.screenshot)
					m.Item(tr("Preview message")).OnClick(w.previewMessage)
					m.Item(tr("Execution location")).Disabled(w.peer.Local() == nil).OnClick(w.isolations)
					m.Separator()
					m.Item(tr("Plan mode")).Checked(w.task.plan.Peek()).OnClick(func() { w.task.plan.Set(!w.task.plan.Peek()) })
					m.Item(tr("Commands")).OnClick(w.palette)
				}).Style(s.Background(soft), s.Radius(16), s.Width(32), s.Height(32), s.TextColor(ink))
				ui.Button("").Label(tr("Mode")).Menu(func(m *ui.Menu) {
					for i, label := range []string{"Standard", "Plan mode"} {
						m.Item(tr(label)).Checked(w.task.plan.Peek() == (i == 1)).OnClick(func() { w.task.plan.Set(i == 1) })
					}
				}).Style(flat, s.Gap(4), s.Padding(5, 4), s.When(w.task.plan, s.TextColor(accent))).Children(func() {
					ui.Icon(botIcon).Style(s.Width(15), s.Height(15))
					ui.Show(func() bool { return width.Get().Width > 525 || w.task.plan.Get() }, func() {
						ui.Text(func() string {
							if w.task.plan.Get() {
								return tr("Plan")
							}
							return tr("Standard")
						}).Style(s.FontSize(12.5), ellipsis)
						ui.Icon(downIcon).Style(s.Width(12), s.Height(12))
					})
				})
				ui.Button("").Label(tr("Permissions")).Menu(w.permissionMenu).Style(flat, s.MinWidth(0), s.Padding(6, 4), s.Gap(4)).Children(func() {
					ui.Icon(shieldIcon).Style(s.Width(13), s.Height(13))
					ui.Show(func() bool { return width.Get().Width > 395 }, func() {
						ui.Text(w.permissionLabel).Style(s.FontSize(12.5), s.FontWeight(s.Medium), ellipsis)
						ui.Icon(downIcon).Style(s.Width(12), s.Height(12))
					})
				})
				ui.Show(func() bool { return !w.remote.Get() && !w.desktop.quick.Get() && width.Get().Width > 315 }, func() {
					ui.Button("").Label(tr("Execution location")).Tooltip(tr("Execution location")).Style(flat, s.Padding(5, 4), s.Gap(3), s.MinWidth(22), s.When(func() bool { return w.isolated.Get() != "" }, s.TextColor(accent))).OnClick(w.isolations).Children(func() {
						ui.Icon(gitIcon).Style(s.Width(14), s.Height(14))
						ui.Show(func() bool { return width.Get().Width > 635 }, func() {
							ui.Text(func() string {
								if w.isolated.Get() != "" {
									return tr("Isolated")
								}
								return tr("Current workspace")
							}).Style(ellipsis, s.FontSize(12))
						})
						ui.Icon(downIcon).Style(s.Width(11), s.Height(11))
					})
				})
				ui.Spacer()
				ui.Button("").Label(tr("Model and permissions")).Menu(w.sessionOptions).Style(flat, s.MinWidth(0), s.Gap(4), s.Padding(6, 6), s.MaxWidth(250)).Children(func() {
					ui.Text(w.modelLabel).Style(s.FontSize(12.5), s.FontWeight(s.Medium), ellipsis).Tooltip(w.selectionLabel)
					ui.Show(func() bool { return width.Get().Width > 380 && w.effortLabel() != "" }, func() {
						ui.Icon(effortIcon).Style(s.Width(14), s.Height(14))
						ui.Text(w.effortLabel).Style(s.FontSize(11), s.FontWeight(s.Medium))
					})
					ui.Icon(downIcon).Style(s.Width(12), s.Height(12))
				})
				ui.Show(func() bool { return w.status.Get() == "Authorization required" }, func() {
					ui.Button(tr("Update access token")).OnClick(w.updateRemoteCredential)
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
						return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0 && len(w.refs.Get()) == 0
					}).OnClick(func() { w.sendMode(true) })
				})
				sendLabel := func() string {
					if w.sending.Get() {
						return tr("Sending…")
					}
					if w.busy() {
						return tr("Queue")
					}
					return tr("Send")
				}
				ui.Button("").Label(sendLabel).Tooltip(sendLabel).Disabled(func() bool {
					return !w.canSubmit() || strings.TrimSpace(w.input.Get()) == "" && len(w.files.Get()) == 0 && len(w.refs.Get()) == 0
				}).Style(flat, s.NoShrink(true), s.Height(32), s.MinWidth(32), s.Radius(16), s.Padding(0, 6), s.Background(accent), s.TextColor(s.Hex("#ffffff")), s.Hover(s.Background(accentHover)), s.Disabled(s.Opacity(.36))).OnClick(w.send).Children(func() {
					ui.Show(func() bool { return w.busy() || w.sending.Get() }, func() {
						ui.Text(sendLabel).Style(s.FontSize(12), strong)
					}, func() { ui.Icon(sendIcon).Style(s.Width(16), s.Height(16)) })
				})
			})
		})
	})
	ui.Show(hasUsage, func() {
		_, mono := fonts()
		ui.Row().Style(s.Justify(s.Center), s.Height(39), s.Padding(4, 10, 8, 10)).Children(func() {
			ui.Button(func() string {
				v := w.view.Get()
				if v == nil {
					return ""
				}
				u := v.Session.SessionUsage
				if w.desktop.prefs.Get().CompactUsage || w.panel.Get() != "" || w.size.Get().Width < 940 {
					return fmt.Sprintf(tr("Session · %s tokens"), tokens(u.Total))
				}
				turns := 0
				for _, row := range w.rows.Get() {
					if row.role == "user" {
						turns++
					}
				}
				summary := fmt.Sprintf(tr("%d turns · In %s · Out %s · Cache %s · Total %s"), turns, tokens(u.Input), tokens(u.Output), tokens(u.Cached), tokens(u.Total))
				if v.Session.ContextEstimate > 0 {
					summary += fmt.Sprintf(tr(" · Context %s"), tokens(v.Session.ContextEstimate))
				}
				return summary
			}).Label(tr("Usage and status")).Tooltip(tr("Usage and status")).Style(flat, muted, s.Font(mono), s.TextColor(quiet), s.FontSize(11), s.Padding(4, 10)).OnClick(w.usage)
		})
	})
}
