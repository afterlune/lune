package workbench

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

var reviewIcon = shape("M12 2l8 4v5q0 7-8 11-8-4-8-11V6ZM8 11l3 3 5-6")

func (w *Window) analysisMenu(m *ui.Menu) {
	draft := w.selected.Peek() == ""
	off := !w.canSubmit()
	m.Item("Review workspace").Disabled(off).OnClick(func() { w.analyze("review", "") })
	m.Item("Review path…").Disabled(off).OnClick(func() {
		w.prompt("Review path", "A path relative to this workspace.", "", "Review", func(file string) { w.analyze("review", file) })
	})
	m.Item("Diagnose task").Disabled(off || draft).OnClick(func() { w.analyze("diagnosis", "") })
}

func (w *Window) analyze(kind, path string) {
	if w.peer == nil || !w.canSubmit() {
		return
	}
	source := w.selected.Peek()
	p := client.Params{}
	if source == "" {
		if kind != "review" {
			w.notice.Set("Choose a source session first")
			return
		}
		if !slices.Contains(w.peer.Hello.Capabilities, "review.draft") {
			w.notice.Set("This service cannot review a draft workspace")
			return
		}
		p["fromDraft"] = true
	} else {
		p["sourceSessionId"] = source
	}
	if path != "" {
		p["path"] = path
	}
	w.submit(kind+".start", source, p)
}

func (w *Window) analysisBar() {
	ui.DynamicOn(func() *client.Analysis {
		if v := w.view.Get(); v != nil {
			return v.Session.Analysis
		}
		return nil
	}, func(link *client.Analysis) {
		if link == nil {
			return
		}
		title := "Read-only review"
		if link.Kind == "diagnosis" {
			title = "Read-only diagnosis"
		}
		ui.Row().Style(s.Padding(6, 18), s.Gap(6), s.Background(side), s.Align(s.Center)).Children(func() {
			ui.Text(title).Style(ellipsis, s.Grow(1), s.TextColor(accent), strong)
			ui.Button("Back").OnClick(func() { w.selectSession(link.SourceSessionID) })
			ui.Button("Report").Disabled(w.blocked).OnClick(w.report)
		})
	})
}

func (w *Window) report() {
	v := w.view.Peek()
	if v == nil || v.Session.Analysis == nil || w.blocked() {
		return
	}
	a := v.Session.Analysis
	method := "review.get"
	if a.Kind == "diagnosis" {
		method = "diagnosis.get"
	}
	request(w, w.session, func(ctx context.Context, c *client.Client) (client.Report, error) {
		var info client.Report
		if err := c.Call(ctx, method, client.Params{"sessionId": v.Session.ID}, &info); err != nil {
			return info, err
		}
		if info.ExecutionID != a.ExecutionID || info.SourceSessionID != a.SourceSessionID {
			return info, errors.New("unexpected report identity")
		}
		if info.SourceAvailable && a.SourceSessionID != "" {
			var state struct {
				Task  client.Task
				Queue []client.QueuedTurn
			}
			err := c.Call(ctx, "runtime.state", client.Params{"sessionId": a.SourceSessionID}, &state)
			if err != nil {
				return info, err
			}
			info.Idle = state.Task.Status == "idle" && len(state.Queue) == 0
		}
		return info, nil
	}, func(info client.Report) {
		w.show("Analysis report", 650, func() {
			status := ""
			switch {
			case info.TurnResult.Status != "completed" || strings.TrimSpace(info.Report) == "":
				status = "The report is not complete."
			case a.SourceSessionID == "":
				status = "This review started from a draft. There is no source task."
			case !info.SourceAvailable:
				status = "Source unavailable."
			case info.Stale || !info.EvidenceVerified:
				status = "Evidence changed · run a new analysis before applying."
			case !info.Idle:
				status = "The source is busy. Return without executing, or check again when idle."
			case w.peer == nil || !slices.Contains(w.peer.Hello.Capabilities, "analysis.apply"):
				status = "This service does not support applying reports."
			}
			if status != "" {
				ui.Text(status).Style(muted)
			}
			if info.Report != "" {
				ui.ScrollView().Style(s.MaxHeight(300), s.MinHeight(80)).Children(func() { markdown.View(info.Report, nil) })
			}
			ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
				if info.SourceAvailable || a.SourceSessionID == "" {
					ui.Button("Return only").OnClick(func() { w.selectSession(a.SourceSessionID) })
				}
				if status == "" {
					ui.PrimaryButton("Apply in source").Disabled(func() bool { return !w.canSubmit() }).OnClick(func() {
						w.dismiss()
						// The server rechecks both the report and source in the admission
						// transaction. Never send the displayed text as a new prompt.
						w.submit("analysis.apply", a.SourceSessionID, client.Params{"sessionId": v.Session.ID})
					})
				}
			})
		})
	})
}
