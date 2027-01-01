package workbench

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Re-execution is an independent admission. Only "Edit and resend" can
// replace later turns. Never forward grants, pending requests or tool output.
func (w *Window) transferMessage(m *message, rerun bool) {
	v := w.view.Peek()
	if v == nil || w.busy() || !w.canSubmit() {
		return
	}
	source := sessionTitle(v.Session)
	if rerun && m.role != "user" {
		var prompt *message
		for _, row := range w.rows.Peek() {
			if row.offset > m.offset {
				break
			}
			if row.role == "user" && row.execution == m.execution {
				prompt = row
			}
		}
		if prompt == nil {
			w.notice.Set(tr("Original request unavailable"))
			return
		}
		m = prompt
	}
	if m.text == nil {
		return
	}
	label := "Hand off to new session…"
	text := m.text.Peek()
	files := slices.Clone(m.files)
	if rerun {
		label = "Run again…"
	} else {
		text = composeText("", []reference{{Title: source + " · " + m.execution, Text: text}})
	}
	draft := ui.NewSignal(text)
	w.show(tr(label), 650, func() {
		ui.Text(source).Style(strong, ellipsis)
		ui.Text(tr("A fresh session will open for review. Nothing is sent automatically.")).Style(muted)
		ui.TextArea(draft).Lines(4, 10).Label(tr("New task")).Focus()
		w.attachmentRow(files, false)
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(tr("Open draft")).Disabled(func() bool { return strings.TrimSpace(draft.Get()) == "" && len(files) == 0 }).OnClick(func() {
				if validate(files) != nil {
					w.task.errorText.Set(tr("Check the attachments before continuing"))
					return
				}
				w.createFromSelection(nil, storedDraft{Text: draft.Peek(), Files: files})
			})
		})
	})
}

func (w *Window) createFromSelection(history []client.Params, data storedDraft) {
	if w.sending.Peek() || !w.ready.Peek() {
		return
	}
	ctx, c, link := w.session, w.peer, w.link
	w.dismiss()
	w.sending.Set(true)
	go func() {
		var created client.Session
		err := c.Call(ctx, "session.create", client.Params{"interactive": false, "history": history}, &created)
		w.post(link, func() {
			w.sending.Set(false)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			if created.ID == "" {
				w.notice.Set(tr("Session unavailable"))
				return
			}
			w.selectSession(created.ID)
			w.input.Set(data.Text)
			w.files.Set(data.Files)
			w.refs.Set(recoveredRefs(data.Refs))
			w.task.plan.Set(data.Plan)
			w.backupDraft(nil)
			w.list(false)
		})
	}()
}

func visiblePrefix(rows []*message, through *message) ([]client.Params, error) {
	var history []client.Params
	for _, m := range rows {
		if (m.role == "user" || m.role == "assistant") && !m.narration && m.text != nil && m.done != nil && m.done.Peek() {
			if body := m.text.Peek(); body != "" {
				history = append(history, client.Params{"type": "message", "role": m.role, "content": body})
			}
		}
		if m == through && len(history) > 0 {
			return history, nil
		}
	}
	return nil, errors.New(tr("This turn is no longer in retained history"))
}
func (w *Window) forkThrough(m *message) {
	v := w.view.Peek()
	if v == nil || w.busy() || w.blocked() {
		return
	}
	history, err := visiblePrefix(w.rows.Peek(), m)
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.show(tr("Fork through this message…"), 670, func() {
		ui.Text(fmt.Sprintf(tr("Copy %d visible messages without attachments, approvals or tool records."), len(history))).Style(muted)
		ui.ScrollView().Style(s.MaxHeight(355)).Children(func() {
			for _, item := range history {
				ui.Text(item["role"].(string)).Style(muted, strong)
				ui.Text(item["content"].(string)).Selectable().Style(s.Margin(0, 0, 12, 0))
			}
		})
		ui.PrimaryButton(tr("Fork session")).OnClick(func() {
			if now := w.view.Peek(); now == nil || now.Session.ID != v.Session.ID || now.Revision != v.Revision {
				w.task.errorText.Set(tr("History changed · try again"))
				return
			}
			w.createFromSelection(history, storedDraft{})
		})
	})
}

func (w *Window) quoteChanges(ctx context.Context, c *client.Client, id, execution, title string, start, end int) {
	text := w.input.Peek()
	go func() {
		all, err := loadTurnChanges(ctx, c, id, execution, true)
		w.post(ctx, func() {
			if err != nil {
				w.task.errorText.Set(err.Error())
				return
			}
			if w.input.Peek() != text || w.composerInput == nil || !w.composerInput.Valid() {
				return
			}
			var summary []string
			for _, file := range all.Files {
				summary = append(summary, fmt.Sprintf("%s  +%d −%d  %s", file.Path, file.Added, file.Removed, file.Omitted))
			}
			if len(summary) == 0 {
				w.task.errorText.Set(tr("No confirmed file changes"))
				return
			}
			if w.addReference(reference{Title: title + " · " + execution, Text: strings.Join(summary, "\n")}) {
				w.dismiss()
				w.composerInput.ReplaceText(start, end, "")
				w.composerInput.Focus()
			}
		})
	}()
}
