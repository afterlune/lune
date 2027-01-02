package workbench

import (
	"fmt"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/local"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// A reference is a frozen copy the user can inspect. File changes can
// invalidate it, but cannot change the outgoing text behind the user's back.
type reference struct {
	Title, Text, Path, Version string
	Start, End                 int
	Whole, Stale               bool
}

func composeText(prompt string, refs []reference) string {
	if len(refs) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString(prompt)
	for _, r := range refs {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("> ")
		b.WriteString(strings.ReplaceAll(r.Title+"\n"+r.Text, "\n", "\n> "))
	}
	return b.String()
}
func (w *Window) addReference(r reference) bool {
	if r.Text == "" {
		return false
	}
	next := append(slices.Clone(w.refs.Peek()), r)
	if len(next) > 12 || len(composeText(w.input.Peek(), next)) > 128<<10 {
		w.notice.Set(tr("References exceed the message limit"))
		return false
	}
	w.refs.Set(next)
	if w.studio.trajectory.Peek() {
		w.showChat("")
	}
	if w.composerInput != nil && w.composerInput.Valid() {
		w.composerInput.Focus()
	}
	return true
}
func (w *Window) codeReference(d *document, title string, start, end int) {
	b := d.state.Buffer
	if start < 0 || end > b.Len() || start >= end {
		return
	}
	if title == "" {
		title = fmt.Sprintf("%s:%d-%d", d.name, b.Pos(start).Line+1, b.Pos(end-1).Line+1)
	}
	r := reference{Title: title, Text: b.Slice(start, end), Start: start, End: end, Whole: start == 0 && end == b.Len()}
	if d.local != nil {
		r.Path, r.Version = d.name, d.saved.Version
		r.Stale = d.changed.Peek()
	}
	w.addReference(r)
}

func (w *Window) reloadReference(i int, r reference) {
	c, ctx := w.peer.Workspace(), w.session
	if c == nil || ctx == nil {
		return
	}
	go func() {
		disk, err := c.Read(r.Path)
		w.post(ctx, func() {
			if err != nil {
				w.notice.Set(tr(err.Error()))
				return
			}
			if i >= len(w.refs.Peek()) || w.refs.Peek()[i] != r {
				return
			}
			b := editor.NewBuffer(disk.Text)
			if d := w.tree.document(r.Path); d != nil && d.state.Buffer.Modified() {
				if d.saved.Version != disk.Version {
					w.notice.Set(tr("File changed on disk · compare"))
					return
				}
				b = d.state.Buffer
			}
			if r.Whole {
				r.End = b.Len()
			} else if r.Version != disk.Version {
				w.notice.Set(tr("File changed · select the lines again"))
				return
			}
			if r.End > b.Len() || r.End <= r.Start {
				w.notice.Set(tr("File changed · select the lines again"))
				return
			}
			r.Text, r.Version, r.Stale = b.Slice(r.Start, r.End), disk.Version, false
			next := slices.Clone(w.refs.Peek())
			next[i] = r
			if len(composeText(w.input.Peek(), next)) > 128<<10 {
				w.notice.Set(tr("References exceed the message limit"))
				return
			}
			w.refs.Set(next)
			w.previewMessage()
		})
	}()
}
func (w *Window) checkReferences(steer bool) {
	if w.verifying.Peek() {
		return
	}
	refs := slices.Clone(w.refs.Peek())
	prompt := w.input.Peek()
	if len(composeText(prompt, refs)) > 128<<10 {
		w.notice.Set(tr("References exceed the message limit"))
		return
	}
	c, ctx := w.peer.Workspace(), w.session
	if ctx == nil {
		return
	}
	w.verifying.Set(true)
	go func() {
		next := slices.Clone(refs)
		changed := make([]bool, len(refs))
		for i, r := range refs {
			if r.Path == "" {
				continue
			}
			if c == nil {
				next[i].Stale = true
				continue
			}
			disk, err := c.Read(r.Path)
			if err != nil || disk.Version != r.Version {
				changed[i] = true
				next[i].Stale = true
				continue
			}
			b := editor.NewBuffer(disk.Text)
			if r.End > b.Len() || b.Slice(r.Start, r.End) != r.Text || r.Whole && r.End != b.Len() {
				next[i].Stale = true
			}
		}
		w.post(ctx, func() {
			w.verifying.Set(false)
			if prompt != w.input.Peek() || !slices.Equal(refs, w.refs.Peek()) {
				return
			}
			for i, r := range refs {
				if r.Path == "" {
					continue
				}
				if d := w.tree.document(r.Path); d != nil && d.state.Buffer.Modified() {
					b := d.state.Buffer
					next[i].Stale = r.Stale || changed[i] || d.changed.Peek() || d.saved.Version != r.Version || r.End > b.Len() || b.Slice(r.Start, r.End) != r.Text || r.Whole && r.End != b.Len()
				}
			}
			w.refs.Set(next)
			if slices.ContainsFunc(next, func(r reference) bool { return r.Stale }) {
				w.notice.Set(tr("Stale reference · refresh or remove before sending"))
				return
			}
			w.sendDraft(steer)
		})
	}()
}
func (w *Window) draftEstimator() func(string) int64 {
	var b strings.Builder
	refs := w.refs.Get()
	b.WriteString(composeText("", refs))
	images := 0
	for _, f := range w.files.Get() {
		b.WriteString(f.Name)
		if f.isImage() {
			images++
		} else {
			b.Write(f.Data)
		}
	}
	estimate := local.DraftEstimator(b.String(), images)
	if len(refs) == 0 {
		return estimate
	}
	return func(prompt string) int64 {
		if prompt != "" {
			prompt += "\n\n"
		}
		return estimate(prompt)
	}
}
func (w *Window) previewMessage() {
	text := composeText(w.input.Peek(), w.refs.Peek())
	files := w.files.Peek()
	w.show(tr("Preview message"), 690, func() {
		ui.Text(fmt.Sprintf(tr("Estimated input · %d tokens"), w.draftEstimator()(w.input.Peek()))).Style(muted)
		ui.ScrollView().Style(s.MaxHeight(345)).Children(func() { ui.Text(text).Selectable() })
		w.attachmentRow(files, false)
		ui.Button(tr("Close")).OnClick(w.dismiss)
	})
}
func (w *Window) contextChips() {
	ui.Show(func() bool { return len(w.refs.Get()) > 0 || len(w.files.Get()) > 0 }, func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
			ui.Row().Style(fill, s.Align(s.Center), s.Gap(5), s.Overflow(s.ScrollX)).Children(func() {
				ui.Dynamic(func() {
					items := w.refs.Get()
					for i, r := range items {
						ui.Row().Style(s.NoShrink(true), s.Align(s.Center), s.Background(subtle), s.Radius(9), s.Gap(3), s.Padding(3, 5), s.When(r.Stale, s.Background(errorBg), s.TextColor(danger))).Children(func() {
							label := r.Title
							if r.Stale {
								label = "! " + label
							}
							ui.Button(label).Tooltip(r.Title).Style(flat, ellipsis, s.MaxWidth(178), s.FontSize(12), s.Padding(3)).OnClick(func() {
								w.show(r.Title, 640, func() { ui.ScrollView().Style(s.MaxHeight(380)).Children(func() { ui.Text(r.Text).Selectable() }) })
							})
							if r.Path != "" {
								iconButton(tr("Refresh"), refreshIcon, func() { w.reloadReference(i, r) }).Style(s.Width(21), s.Height(22))
							}
							iconButton(tr("Remove ")+r.Title, closeIcon, func() { w.refs.Set(slices.Delete(slices.Clone(items), i, i+1)) }).Style(s.Width(21), s.Height(22))
						})
					}
				})
			})
			estimate := ui.NewMemoFunc(w.draftEstimator, nil)
			ui.Button(func() string { return fmt.Sprintf("≈ %d tokens", estimate.Get()(w.input.Get())) }).Label(tr("Preview message")).Style(flat, muted, s.NoShrink(true)).OnClick(w.previewMessage)
		})
	})
}

func (w *Window) staleReferences(name string) {
	refs := slices.Clone(w.refs.Peek())
	for i, r := range refs {
		if r.Path == name {
			refs[i].Stale = true
		}
	}
	w.refs.Set(refs)
}
