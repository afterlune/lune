package workbench

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type requestCard struct {
	key, title string
	show       func()
}

func (w *Window) pending(v *client.View) []requestCard {
	var cards []requestCard
	add := func(key, title string, body func()) {
		cards = append(cards, requestCard{key, title, func() {
			w.task.errorText.Set("")
			w.dialog.Set(&dialog{title: title, width: 620, body: body, wait: key})
		}})
	}
	if v == nil {
		return cards
	}
	for _, p := range v.Pending {
		switch {
		case p.Approval != nil:
			a := p.Approval
			add("approve/"+a.ID, tr("Approval required · ")+a.Tool, func() { w.approval(a) })
		case p.ToolRecovery != nil:
			t := p.ToolRecovery
			add("tool/"+t.InvocationID, tr("Verify tool result · ")+t.Tool, func() { w.toolRecovery(t) })
		case p.UserQuestion != nil:
			q := p.UserQuestion
			add("question/"+q.ExecutionID+"/"+q.RunID+"/"+q.InvocationID+"/"+q.CallID, tr("Lune has a question"), func() { w.question(q) })
		case p.ExternalWait != nil:
			wait := p.ExternalWait
			if wait.Kind == "device_receipt" {
				add("wait/"+wait.ID, tr("Waiting for device receipt"), func() { w.deviceReceipt(wait) })
			} else {
				add("wait/"+wait.ID, tr("Waiting · ")+wait.Tool, func() { w.external(wait) })
			}
		}
	}
	for _, i := range w.task.live.Get() {
		add("mcp/"+i.ID, tr("Interaction · ")+i.ServerName, func() { w.interaction(i) })
	}
	return cards
}

func (w *Window) reconcilePending() {
	d := w.dialog.Peek()
	if d != nil && d.wait != "" && !slices.ContainsFunc(w.pending(w.view.Peek()), func(c requestCard) bool { return c.key == d.wait }) {
		w.dismiss()
	}
}

func (w *Window) requests(cards []requestCard) {
	if len(cards) == 1 {
		cards[0].show()
		return
	}
	w.show(tr("Pending requests"), 480, func() {
		ui.ScrollView().Style(s.MaxHeight(320)).Children(func() {
			for _, card := range cards {
				ui.Button(card.title).OnClick(card.show).Style(flat, s.Justify(s.Start))
			}
		})
	})
}

func (w *Window) resolve(method string, p client.Params) {
	d := w.dialog.Peek()
	if d == nil || d.wait == "" || w.blocked() {
		return
	}
	if !slices.ContainsFunc(w.pending(w.view.Peek()), func(c requestCard) bool { return c.key == d.wait }) {
		w.dismiss()
		w.notice.Set(tr("Request is no longer pending"))
		return
	}
	w.act(method, p, func() {
		if w.dialog.Peek() == d {
			w.dismiss()
		}
	})
}

func details(text string) {
	if text == "" {
		return
	}
	ui.ScrollView().Style(s.Background(side), s.MaxHeight(205), s.MinHeight(44), s.Radius(8)).Children(func() {
		ui.Text(text).Selectable().Style(s.Padding(10, 12), s.FontSize(13))
	})
}

func (w *Window) approval(a *client.Approval) {
	if a.AgentID != "" && a.AgentID != "lead" {
		ui.Text(tr("Agent · ") + a.AgentID).Style(muted)
	}
	if a.Reason != "" {
		ui.Text(a.Reason).Selectable()
	}
	if g := a.PathGrant; g != nil {
		ui.Text(g.Access + " · " + g.Path).Selectable().Style(strong)
	}
	details(pretty(a.Arguments))
	choice := func(value string) { w.resolve("approval.resolve", client.Params{"id": a.ID, "decision": value}) }
	confirmed := ui.NewSignal(false)
	if a.RequireExplicitConfirmation {
		ui.Checkbox(confirmed, tr("I have reviewed and explicitly confirm this operation."))
	}
	ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Button(tr("Deny")).Disabled(w.blocked).OnClick(func() { choice("deny") })
		ui.Spacer()
		if !a.RequireExplicitConfirmation {
			label := tr("Allow same action this session")
			if a.PathGrant != nil {
				label = tr("Allow directory this session")
			}
			ui.Button(label).Disabled(w.blocked).OnClick(func() { choice("allow_session") })
		}
		ui.Button(tr("Allow once")).Disabled(func() bool { return w.blocked() || a.RequireExplicitConfirmation && !confirmed.Get() }).OnClick(func() { choice("allow_once") })
	})
}

func (w *Window) toolRecovery(t *client.ToolRecovery) {
	ui.Text(tr("The result is unknown. Check what actually happened before continuing."))
	details(pretty(t.Arguments))
	result := ui.NewSignal("")
	ui.TextArea(result).Lines(2, 5).Placeholder(tr("Verified result")).Label(tr("Verified result"))
	submit := func(decision string) {
		p := client.Params{"invocationId": t.InvocationID, "decision": decision}
		if decision == "resolve" {
			p["output"] = result.Peek()
		}
		w.resolve("toolRecovery.resolve", p)
	}
	ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Button(tr("Skip")).Disabled(w.blocked).OnClick(func() { submit("skip") })
		if t.RetryAllowed {
			ui.Button(tr("Retry tool")).Disabled(w.blocked).OnClick(func() { submit("retry") })
		}
		ui.Spacer()
		ui.PrimaryButton(tr("Record result")).Disabled(func() bool { return w.blocked() || strings.TrimSpace(result.Get()) == "" }).OnClick(func() { submit("resolve") })
	})
}

func (w *Window) interaction(i client.Interaction) {
	details(pretty(i.Request))
	value := ui.NewSignal("")
	ui.TextArea(value).Lines(3, 7).Placeholder(tr("JSON response")).Label(tr("JSON response"))
	send := func(resp any) { w.resolve("interaction.resolve", client.Params{"id": i.ID, "response": resp}) }
	ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Button(tr("Decline")).Disabled(w.blocked).OnClick(func() { send(client.Params{"action": "decline"}) })
		ui.Spacer()
		ui.PrimaryButton(tr("Send response")).Disabled(func() bool { return w.blocked() || !json.Valid([]byte(value.Get())) }).OnClick(func() { send(json.RawMessage(value.Peek())) })
	})
}

func (w *Window) deviceReceipt(wait *client.Wait) {
	var target struct{ Device, KeyID, WorkspaceBinding, SessionID, ExecutionID, InvocationID, Operation, Nonce string }
	if json.Unmarshal(wait.Metadata, &target) != nil || target.Device == "" || target.KeyID == "" ||
		target.Nonce == "" || target.Nonce != wait.WaitID || target.Operation != wait.Tool ||
		target.InvocationID == "" || target.InvocationID != wait.ToolInvocationID ||
		target.ExecutionID == "" || target.ExecutionID != wait.ExecutionID ||
		target.SessionID != w.selected.Peek() || target.WorkspaceBinding == "" || target.WorkspaceBinding != w.target.binding {
		ui.Text(tr("Device request does not match this task. Reconnect to refresh it.")).Style(s.TextColor(danger))
		return
	}
	ui.Text(tr("Target device · ") + target.Device).Style(strong).Selectable()
	ui.Text(tr("Execution host · ") + w.workspaceName()).Style(muted).Selectable()
	details(tr("Device key · ") + target.KeyID + "\n" + tr("Workspace binding · ") + target.WorkspaceBinding + "\n" + tr("Execution · ") + target.ExecutionID + "\n" + tr("Invocation · ") + target.InvocationID)
	ui.Text(tr("Copy the request to the target device. Run lune-core device-receipt there and paste the signed JSON here. This task stays paused while the device is offline.")).Style(muted)
	value := ui.NewSignal("")
	ui.TextArea(value).Lines(3, 5).Placeholder(tr("Signed receipt JSON")).Label(tr("Signed receipt JSON"))
	ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
		ui.Button(tr("Copy device request")).OnClick(func() { w.ui.Clipboard().SetText(string(wait.Metadata)) })
		ui.Spacer()
		ui.PrimaryButton(tr("Verify and resume")).Disabled(func() bool { return w.blocked() || !json.Valid([]byte(value.Get())) }).OnClick(func() {
			w.resolve("externalWait.complete", client.Params{"requestId": wait.ID, "output": value.Peek()})
		})
	})
}

func (w *Window) external(wait *client.Wait) {
	ui.Text(wait.Reason)
	details(pretty(wait.Metadata))
	value := ui.NewSignal("")
	ui.TextArea(value).Lines(2, 5).Placeholder(tr("Result or error")).Label(tr("External result"))
	resolve := func(field string) {
		w.resolve("externalWait.complete", client.Params{"requestId": wait.ID, field: value.Peek()})
	}
	off := func() bool { return w.blocked() || strings.TrimSpace(value.Get()) == "" }
	ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
		ui.Button(tr("Report error")).Disabled(off).OnClick(func() { resolve("error") })
		ui.Button(tr("Record result")).Disabled(off).OnClick(func() { resolve("output") })
	})
}

func (w *Window) question(q *client.QuestionRequest) {
	fields := make([]*ui.Signal[string], len(q.Questions))
	for i, item := range q.Questions {
		value := ""
		if q.Draft != nil {
			for _, d := range q.Draft.Responses {
				if d.QuestionID != item.ID {
					continue
				}
				switch {
				case d.CustomAnswer != "":
					value = d.CustomAnswer
				case d.Notes != "":
					value = d.Notes
				case d.SelectedOption >= 0 && d.SelectedOption < len(item.Options):
					value = item.Options[d.SelectedOption].Label
				}
			}
		}
		fields[i] = ui.NewSignal(value)
	}
	ui.ScrollView().Style(s.MaxHeight(320), s.MinHeight(100)).Children(func() {
		ui.Column().Style(s.Gap(9)).Children(func() {
			for i, item := range q.Questions {
				ui.Text(fmt.Sprintf("%d. %s", i+1, item.Question)).Style(strong)
				for _, opt := range item.Options {
					label := opt.Label
					if opt.Recommended {
						label += tr("  ·  Recommended")
					}
					ui.Button("").Label(opt.Label).OnClick(func() { fields[i].Set(opt.Label) }).Style(flat, s.Justify(s.Start), s.When(func() bool { return fields[i].Get() == opt.Label }, s.Background(tint))).Children(func() {
						ui.Column().Style(s.Grow(1), s.Gap(2)).Children(func() {
							ui.Text(label)
							if opt.Description != "" {
								ui.Text(opt.Description).Style(muted)
							}
						})
					})
				}
				ui.TextArea(fields[i]).Lines(1, 4).Placeholder(tr("Your answer")).Label(item.Question).Style(s.MinHeight(32))
			}
		})
	})
	draft := func() client.QuestionDraft {
		var out client.QuestionDraft
		for i, item := range q.Questions {
			text := fields[i].Peek()
			selected := -1
			for j, opt := range item.Options {
				if opt.Label == text {
					selected = j
					break
				}
			}
			if out.CurrentQuestionID == "" && text == "" {
				out.CurrentQuestionID = item.ID
			}
			out.Responses = append(out.Responses, client.DraftAnswer{QuestionID: item.ID, SelectedOption: selected, CustomAnswer: text})
		}
		return out
	}
	// Coalesce edits without touching the suspended call. An explicit
	// submit always uses the full wait identity, independently of the draft.
	status := ui.NewSignal("")
	if w.peer != nil && slices.Contains(w.peer.Hello.Capabilities, "question.draft") {
		shown := w.dialog.Peek()
		ui.WatchFunc(func() []string {
			out := make([]string, len(fields))
			for i, field := range fields {
				out[i] = field.Get()
			}
			return out
		}, func(_, prev []string) {
			if prev == nil {
				return
			}
			status.Set("")
			var cancel func()
			var attempt func()
			attempt = func() {
				if w.dialog.Peek() != shown || !w.ready.Peek() {
					return
				}
				if w.blocked() {
					cancel = w.ui.After(400*time.Millisecond, attempt)
					return
				}
				status.Set(tr("Saving…"))
				w.act("question.saveDraft", client.Params{"wait": q.Wait(), "draft": draft()}, func() { status.Set(tr("Draft saved")) })
			}
			cancel = w.ui.After(400*time.Millisecond, attempt)
			ui.OnCleanup(func() { cancel() })
		}, slices.Equal)
	}
	ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
		ui.Text(status).Style(muted, s.Grow(1))
		ui.Button(tr("Save draft")).Disabled(w.blocked).OnClick(func() {
			w.resolve("question.saveDraft", client.Params{"wait": q.Wait(), "draft": draft()})
		})
		ui.PrimaryButton(tr("Send answers")).Disabled(func() bool {
			if w.blocked() || len(fields) == 0 {
				return true
			}
			for _, field := range fields {
				if strings.TrimSpace(field.Get()) == "" {
					return true
				}
			}
			return false
		}).OnClick(func() {
			answer := q.Wait()
			var values []client.Params
			for i, item := range q.Questions {
				values = append(values, client.Params{"question_id": item.ID, "answer": fields[i].Peek()})
			}
			answer["answers"] = values
			w.resolve("question.resolve", client.Params{"answer": answer})
		})
	})
}
