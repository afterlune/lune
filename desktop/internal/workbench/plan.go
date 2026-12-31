package workbench

import (
	"regexp"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

// Keep code examples literal. Only the service can validate the completed
// source and admit an implementation turn.
var codeSpan = regexp.MustCompile("(?s)```.*?```|`[^`\\n]+`")

func proposedPlan(text string) (before, body, after string) {
	if !strings.Contains(text, "<proposed_plan>") {
		return
	}
	masked := codeSpan.ReplaceAllStringFunc(text, func(s string) string { return strings.Repeat(" ", len(s)) })
	const open = "<proposed_plan>"
	i := strings.Index(masked, open)
	if i < 0 || strings.Count(masked, open) != 1 {
		return
	}
	j, close := -1, ""
	for _, marker := range []string{"</proposed_plan>", "<proposed_plan_end/>"} {
		idx := strings.Index(masked[i+len(open):], marker)
		if idx >= 0 && (j < 0 || idx < j) {
			j, close = idx, marker
		}
	}
	if j < 0 {
		return
	}
	end := i + len(open) + j
	plan := strings.TrimSpace(text[i+len(open) : end])
	if strings.Trim(plan, ". …-\n\t") == "" {
		return
	}
	return strings.TrimSpace(text[:i]), plan, strings.TrimSpace(text[end+len(close):])
}

func (w *Window) planMessage(m *message) bool {
	if !m.done.Peek() {
		return false
	}
	before, plan, after := proposedPlan(m.text.Peek())
	if plan == "" {
		return false
	}
	if before != "" {
		markdown.View(before, nil)
	}
	ui.Column().Style(s.Gap(10), s.Padding(16), s.Background(side), s.Radius(12)).Children(func() {
		ui.Text(tr("Proposed plan")).Style(strong, s.TextColor(accent))
		markdown.View(plan, nil)
		ui.Show(func() bool {
			v := w.view.Get()
			return v != nil && v.CanImplement() && v.CompletedSourceID == m.execution
		}, func() {
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				ui.Button(tr("New context")).Disabled(func() bool { return !w.canSubmit() }).OnClick(func() { w.implement(m.execution, "new_context") })
				ui.PrimaryButton(tr("Implement plan")).Disabled(func() bool { return !w.canSubmit() }).OnClick(func() { w.implement(m.execution, "same_context") })
			})
		})
	})
	if after != "" {
		markdown.View(after, nil)
	}
	return true
}
func (w *Window) implement(id, mode string) {
	v := w.view.Peek()
	if !w.canSubmit() || v == nil || !v.CanImplement() || v.CompletedSourceID != id {
		return
	}
	w.submit("turn.implementPlan", v.Session.ID, client.Params{"sessionId": v.Session.ID, "sourceExecutionId": id, "mode": mode})
}
