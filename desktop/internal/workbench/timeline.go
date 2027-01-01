package workbench

import (
	"fmt"
	"maps"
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
					ui.Column().Group().Style(s.Grow(1), s.MaxWidth(w.contentWidth), s.MinWidth(0), s.Margin(0, 8, 0, 0), s.When(func() bool { return row.Index() == 0 }, s.Margin(18, 8, 0, 0)), s.Gap(5), s.When(func() bool { return w.reading.match.Get() == m.key }, s.Background(tint), s.Radius(10))).Children(func() { w.renderRow(m) })
				})
			}).RowStyle(s.Padding(7, 20)).Style(fill).FollowEnd()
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
		ui.Row().Style(s.Justify(s.End)).Children(func() {
			w.selectableMessage().Style(s.MinWidth(0), s.MaxWidth(func() float32 { return w.contentWidth() * .79 }), s.Background(userPill), s.Padding(8, 14), s.Radius(21), s.Gap(6)).Children(func() {
				if m.text.Peek() != "" {
					ui.DynamicOn(func() [2]int { p := w.desktop.prefs.Get(); return [2]int{p.BodySize, p.CodeSize} }, func([2]int) {
						options := w.markdownOptions()
						options.Theme.FontSize++
						options.Theme.CodeSize = float32(w.desktop.prefs.Peek().CodeSize) / options.Theme.FontSize
						options.Theme.LineHeight = 1.65
						markdown.View(m.text, options)
					})
				}
				w.attachmentRow(m.files, false)
			})
		})
		ui.Row().Style(reveal, s.Justify(s.End), s.Height(32), s.Align(s.Start), s.Gap(3)).Children(func() {
			w.messageActions(m)
			iconButton(tr("Copy message"), copyIcon, func() { w.ui.Clipboard().SetText(m.text.Peek()) }).Style(muted, s.Width(26), s.Height(26))
			iconButton(tr("Edit and resend"), editIcon, func() { w.edit(m) }).Disabled(func() bool { return !w.canSubmit() || w.busy() }).Style(muted, s.Width(26), s.Height(26))
		})
	case "reasoning":
		w.disclosure(m.key, tr("Reasoning"), "", 0, false, func() { ui.Text(m.text).Selectable().Style(muted) })
	case "tools":
		w.toolGroup(m)
	default:
		if m.narration {
			ui.Text(m.text).Selectable().Style(muted)
			return
		}
		if m.execution != "" && m.done.Peek() {
			w.turnSummary(m)
		}
		if w.planMessage(m) {
			return
		}
		w.selectableMessage().Children(func() {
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
			w.resultCard(m)
			ui.Row().Style(reveal).Children(func() {
				w.messageActions(m)
				iconButton(tr("Copy answer"), copyIcon, func() { w.ui.Clipboard().SetText(m.text.Peek()) }).Style(muted, s.Width(26), s.Height(26))
			})
		})
	}
}

func (w *Window) toolGroup(m *message) {
	calls := m.tools
	var names []string
	failed := false
	for _, call := range calls {
		if len(names) < 3 && !slices.Contains(names, call.name) {
			names = append(names, call.name)
		}
		status, _, _ := strings.Cut(call.outcome, " · ")
		failed = failed || status == "failed" || status == "failure"
	}
	title := fmt.Sprintf(tr("%d tool calls"), len(calls))
	ui.Column().Style(s.BorderWidth(0, 0, 1, 0), s.BorderColor(line), s.When(failed, s.BorderColor(errorLine))).Children(func() {
		w.disclosure(m.key, title, strings.Join(names, ", "), len(calls), failed, func() {
			for _, call := range calls {
				ui.Column().Style(s.Padding(10, 12), s.Gap(6), s.Background(canvas), s.Radius(7)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(10)).Children(func() {
						ui.Text(call.name).Style(strong, ellipsis, s.Grow(1), s.FontSize(13))
						ui.Text(tr(call.outcome)).Style(muted, ellipsis)
						ui.Button(func() string {
							event := w.studio.trace.log.Get().tools[callKey{m.execution, call.invocation}]
							return elapsed(event.Duration)
						}).Label(tr("Show tool in trajectory")).Tooltip(tr("Show tool in trajectory")).Style(flat, muted, s.TextColor(accent)).OnClick(func() {
							w.showTrace(m.key)
							trace := &w.studio.trace
							trace.anchor = "tool/" + call.id
							details := maps.Clone(trace.details.Peek())
							details[trace.anchor] = true
							trace.details.Set(details)
						})
					})
					if call.args != "" {
						ui.Text(call.args).Selectable().Style(muted)
					}
					if call.output != "" {
						ui.Text(call.output).Selectable().Style(s.FontSize(13))
					}
				})
			}
		})
	})
}

func (w *Window) fold(title string, body func()) {
	w.disclosure(title, title, "", 0, false, body)
}

func (w *Window) disclosure(key, title, detail string, count int, failed bool, body func()) {
	open := w.disclosureState(key)
	ui.Button("").Label(title).Style(flat, muted, s.Justify(s.Start), s.Gap(8), s.Padding(9, 11), s.MinHeight(39)).OnClick(func() {
		if w.reading.list != nil && w.reading.list.Valid() {
			w.reading.list.HoldPlace()
		}
		open.Set(!open.Peek())
	}).Children(func() {
		ui.Icon(func() *ui.SVG {
			if open.Get() {
				return downIcon
			}
			return rightIcon
		}).Style(s.Width(14), s.Height(14))
		if count > 0 {
			ui.Icon(terminalIcon).Style(s.Width(14), s.Height(14))
			ui.Text(tr("Tool calls")).Style(strong)
		} else {
			ui.Text(title).Style(strong)
		}
		if detail != "" {
			_, mono := fonts()
			ui.Text(detail).Style(ellipsis, s.Grow(1), s.TextColor(quiet), s.Font(mono), s.FontSize(10.5))
		}
		if failed {
			ui.Text(tr("failed")).Style(s.TextColor(danger), s.Background(errorBg), s.Radius(5), s.Padding(2, 5), strong)
		}
		if count > 0 {
			ui.Text(fmt.Sprint(count)).Style(s.Background(canvas), s.BorderWidth(.5), s.BorderColor(line), s.Padding(2, 6), s.FontSize(11), s.Radius(10))
		}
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
