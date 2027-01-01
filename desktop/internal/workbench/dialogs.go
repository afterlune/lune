package workbench

import (
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type dialog struct {
	resume   *dialog
	settings *configEditor
	wait     string
	title    string
	width    float32
	body     func()
}

func (w *Window) show(title string, width float32, body func()) {
	w.task.errorText.Set("")
	w.dialog.Set(&dialog{title: title, width: width, body: body})
}
func (w *Window) dismiss() { w.dialog.Set(nil) }

func (w *Window) dialogs() {
	ui.Watch(w.dialog.Get, func(next, prev *dialog) {
		if next != nil || prev == nil || w.life.Err() != nil || w.link != nil && w.link.Err() != nil {
			return
		}
		if prev.resume != nil {
			w.dialog.Set(prev.resume)
			return
		}
		if d := prev.settings; d != nil && !d.saving && d.changed() {
			d.confirmDiscard(prev, nil)
		}
	})
	ui.DialogFor(w.dialog, func(d *dialog, panel ui.Element) {
		if d.settings != nil {
			d.settings.settingsView(panel, d)
			return
		}
		panel.Label(d.title).Material(frosted{surface}).Style(s.Width(d.width), s.MaxWidth(s.Fill), s.MaxHeight(s.Fill), s.Padding(20), s.Gap(14), raised, s.Radius(22))
		ui.Row().Style(s.Align(s.Center), s.Gap(12)).Children(func() {
			ui.Text(d.title).Style(strong, s.FontSize(17), s.Grow(1), ellipsis)
			iconButton(tr("Close"), closeIcon, w.dismiss)
		})
		d.body()
		w.dialogError()
	})
}

func (w *Window) confirm(title, detail, action string, run func()) {
	w.show(title, 470, func() {
		ui.Text(detail).Selectable().Style(s.MaxLines(12))
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss).Focus()
			ui.PrimaryButton(action).OnClick(func() { w.dismiss(); run() })
		})
	})
}

func (w *Window) prompt(title, description, value, action string, run func(string)) {
	draft := ui.NewSignal(value)
	save := func() {
		v := strings.TrimSpace(draft.Peek())
		if v != "" {
			w.dismiss()
			run(v)
		}
	}
	w.show(title, 460, func() {
		if description != "" {
			ui.Text(description).Style(muted)
		}
		field := ui.TextInput(draft).OnSubmit(save)
		field.Label(title).Focus()
		field.SetTextSelection(0, len([]rune(value)))
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(action).Disabled(func() bool { return strings.TrimSpace(draft.Get()) == "" }).OnClick(save)
		})
	})
}

func (w *Window) dialogError() {
	ui.Show(func() bool { return w.task.errorText.Get() != "" }, func() { ui.Text(w.task.errorText).Selectable().Style(muted, s.MaxLines(4)) })
}
