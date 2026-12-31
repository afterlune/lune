package workbench

import (
	"fmt"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

var (
	copyIcon = shape("M10 9h9q2 0 2 2v8q0 2-2 2h-9q-2 0-2-2v-8q0-2 2-2ZM15 5V4q0-1-2-1H5q-2 0-2 2v9q0 2 2 2")
	editIcon = shape("M4 16L17 3l4 4L8 20l-5 1ZM14 6l4 4")
)

func (w *Window) history() {
	ui.Column().Style(fill).Children(func() {
		ui.Show(func() bool { return len(w.rows.Get()) == 0 }, w.start, func() {
			l := ui.List(w.rows, func(m *message) string { return m.key }, func(m *message, row ui.ListRow) {
				w.reading.track(m, row)
				ui.Row().Style(s.Grow(1), s.MinWidth(0), s.Justify(s.Center)).Children(func() {
					ui.Column().Style(s.Grow(1), s.MaxWidth(820), s.MinWidth(0), s.Gap(5), s.When(func() bool { return w.reading.match.Get() == m.key }, s.Background(tint), s.Radius(10))).Children(func() { w.renderRow(m) })
				})
			}).RowStyle(s.Padding(10, 26)).Style(fill).FollowEnd()
			w.reading.list = l
			ui.AfterFrame(w.readFrame)
			ui.Show(func() bool { return !l.AtEnd() }, func() {
				ui.Row().Style(s.Justify(s.Center), s.Padding(2, 4)).Children(func() {
					ui.Button(tr("Jump to latest")).Style(flat, muted, s.Background(side)).OnClick(w.reading.bottom)
				})
			})
		})
	})
}

func (w *Window) renderRow(m *message) {
	switch m.role {
	case "user":
		ui.Row().Style(s.Justify(s.End), s.Align(s.Center), s.Gap(4)).Children(func() {
			iconButton(tr("Copy message"), copyIcon, func() { w.ui.Clipboard().SetText(m.text.Peek()) }).Style(muted, s.Width(24), s.Height(24))
			iconButton(tr("Edit and resend"), editIcon, func() { w.edit(m) }).Disabled(func() bool { return !w.canSubmit() || w.busy() }).Style(muted)
			ui.Column().Style(s.MinWidth(0), s.MaxWidth(620), s.Background(tint), s.Padding(11, 15), s.Radius(14), s.Gap(6)).Children(func() {
				if m.text.Peek() != "" {
					ui.Text(m.text).Selectable()
				}
				w.attachmentRow(m.files, false)
			})
		})
	case "reasoning":
		w.fold(tr("Reasoning"), func() { ui.Text(m.text).Selectable().Style(muted) })
	case "tools":
		label := fmt.Sprintf(tr("%d tool calls"), len(m.tools))
		if len(m.tools) == 1 {
			label = m.tools[0].name + "  ·  " + m.tools[0].outcome
		}
		w.fold(label, func() {
			for _, call := range m.tools {
				ui.Text(call.name + "   " + tr(call.outcome)).Style(strong)
				if call.args != "" {
					ui.Text(call.args).Selectable().Style(muted)
				}
				if call.output != "" {
					ui.Text(call.output).Selectable().Style(s.FontSize(13))
				}
			}
		})
	default:
		if m.narration {
			ui.Text(m.text).Selectable().Style(muted)
			return
		}
		if w.planMessage(m) {
			return
		}
		ui.Column().Selectable().CopyData(markdown.CopyData).Children(func() {
			ui.DynamicOn(func() [2]int { p := w.desktop.prefs.Get(); return [2]int{p.BodySize, p.CodeSize} }, func([2]int) {
				options := w.markdownOptions()
				// Replaying text on remount would measure an empty row and
				// immediately scroll past the saved reading position.
				if w.reading.restore.key == m.key || w.reading.manual || w.reading.held {
					options.Reveal = &markdown.Reveal{Unit: markdown.AtOnce}
				}
				markdown.Stream(m.text, m.done, options)
			})
		})
		ui.Show(m.done, func() {
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				iconButton(tr("Copy answer"), copyIcon, func() { w.ui.Clipboard().SetText(m.text.Peek()) }).Style(muted, s.Width(23), s.Height(23))
			})
		})
	}
}

func (w *Window) fold(title string, body func()) {
	open := ui.NewSignal(w.desktop.prefs.Peek().Details)
	ui.Button(func() string {
		if open.Get() {
			return "⌄   " + title
		}
		return "›   " + title
	}).Style(flat, muted, s.Justify(s.Start)).OnClick(func() {
		if w.reading.list != nil {
			w.reading.list.HoldPlace()
		}
		open.Set(!open.Peek())
	})
	ui.Show(open, func() {
		ui.ScrollView().Style(s.MaxHeight(320), s.Background(side), s.Radius(8)).Children(func() {
			ui.Column().Style(s.Padding(12), s.Gap(8), s.MinWidth(0)).Children(body)
		})
	})
}

func (w *Window) edit(m *message) {
	if !w.canSubmit() || w.busy() {
		return
	}
	v := w.view.Peek()
	if v == nil {
		return
	}
	turns := 0
	for _, e := range v.Entries[m.offset:] {
		if e.Item.Role == "user" && e.Item.Type == "message" {
			turns++
		}
	}
	original := m.text.Peek()
	value := ui.NewSignal(original)
	files := ui.NewSignalFunc(slices.Clone(m.files), func(_, _ []attachment) bool { return false })
	w.preview(turns, func(p preview) {
		if p.Removed != turns || p.Digest == "" || w.view.Peek() == nil || w.view.Peek().Revision != v.Revision {
			w.notice.Set(tr("History changed · refresh the session before editing"))
			w.subscription.Refresh()
			return
		}
		w.show(tr("Edit and resend"), 580, func() {
			ui.Text(fmt.Sprintf(tr("Replace the last %d user turns. Files stay unchanged."), turns)).Style(muted)
			ui.TextArea(value).Lines(3, 8).Label(tr("Edited message")).Focus()
			ui.Dynamic(func() {
				selected := files.Get()
				for i, a := range selected {
					ui.Row().Style(s.Align(s.Center)).Children(func() {
						ui.Text(a.Name).Style(ellipsis, s.Grow(1))
						iconButton(tr("Remove ")+a.Name, closeIcon, func() { files.Set(slices.Delete(slices.Clone(selected), i, i+1)) })
					})
				}
			})
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				ui.Button(tr("Cancel")).OnClick(w.dismiss)
				ui.PrimaryButton(tr("Replace and send")).Disabled(func() bool {
					return !w.canSubmit() || w.busy() || strings.TrimSpace(value.Get()) == "" && len(files.Get()) == 0
				}).OnClick(func() {
					if w.view.Peek() == nil || w.view.Peek().Revision != v.Revision {
						w.dismiss()
						w.notice.Set(tr("History changed · try again"))
						return
					}
					w.dismiss()
					params := client.Params{"turns": turns, "historyDigest": p.Digest, "input": value.Peek(), "mode": "start_if_idle"}
					if len(files.Peek()) > 0 {
						if err := validate(files.Peek()); err != nil {
							w.notice.Set(err.Error())
							return
						}
						params["attachments"] = files.Peek()
					}
					w.submit("turn.replaceHistory", v.Session.ID, params)
				})
			})
		})
	})
}
