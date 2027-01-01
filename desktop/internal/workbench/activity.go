package workbench

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type activity struct {
	id, name, role, task, model, status, detail, output, reasoning string
	report                                                         *client.AgentReport
	tools                                                          int
}

func appendTail(prev, delta string) string {
	const limit = 32 << 10
	text := prev + delta
	if len(text) <= limit {
		return text
	}
	text = text[len(text)-limit:]
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return "…" + strings.Clone(text)
}

func (w *Window) observe(e client.Event) {
	t := &w.task
	switch e.Kind {
	case "task_started":
		t.started, _ = time.Parse(time.RFC3339Nano, e.OccurredAt)
		if t.started.IsZero() {
			t.started = time.Now()
		}
		t.agents.Set(nil)
		t.status.Set(tr("Working"))
	case "task_finished", "task_discarded":
		t.status.Set("")
		t.started = time.Time{}
		if e.Error != "" {
			w.notice.Set(e.Error)
		}
	case "context_compaction":
		if c := e.Compaction; c != nil {
			switch c.Stage {
			case "started", "start":
				t.status.Set(tr("Compacting"))
			case "completed", "finished":
				t.status.Set(tr("Working"))
				w.notice.Set(fmt.Sprintf(tr("Compacted · %d → %d · %s"), c.BeforeTokens, c.AfterTokens, c.Backend))
			default:
				if c.Error != "" {
					w.notice.Set(c.Error)
				}
			}
		}
		return
	case "model_retry":
		t.status.Set(tr("Retrying"))
	case "model_recovery_resumed":
		t.status.Set(tr("Resuming"))
	case "tool_started", "tool_finished", "agent_started", "agent_finished", "model_stream":
	default:
		return
	}
	id := e.AgentID
	if id == "" {
		id = "lead"
	}
	agents := slices.Clone(t.agents.Peek())
	i := slices.IndexFunc(agents, func(a activity) bool { return a.id == id })
	if i < 0 {
		i = len(agents)
		agents = append(agents, activity{id: id, name: id, status: "running"})
	}
	a := &agents[i]
	if e.AgentName != "" {
		a.name = e.AgentName
	}
	if e.AgentRole != "" {
		a.role = e.AgentRole
	}
	if e.AgentTask != "" {
		a.task = e.AgentTask
	}
	if e.Team != nil {
		a.report = e.Team
	}
	if e.ModelProfile != "" {
		a.model = e.ModelProfile
	}
	if e.Model != "" {
		a.model = e.Model
	}
	switch e.Kind {
	case "agent_started":
		a.status = "running"
		a.output = ""
		a.report = nil
	case "tool_started":
		if e.Tool != nil {
			a.tools++
			a.detail = e.Tool.Name
		}
	case "tool_finished":
		a.detail = tr("Working")
	case "agent_finished", "task_finished", "task_discarded":
		a.status = e.Status
		if a.status == "" {
			a.status = "finished"
		}
		a.detail = e.Error
	case "model_stream":
		if stream := e.Stream; stream != nil {
			switch stream.Type {
			case "reasoning_delta":
				a.detail = tr("Thinking")
				a.reasoning = appendTail(a.reasoning, stream.Delta)
			case "text_delta":
				a.detail = tr("Writing")
				if id != "lead" {
					a.output = appendTail(a.output, stream.Delta)
				}
			}
		}
	}
	if id == "lead" && a.detail != "" {
		t.status.Set(a.detail)
	}
	t.agents.Set(agents)
}

func (w *Window) elapsed() {
	start := w.task.started
	if start.IsZero() {
		return
	}
	label := func() string {
		d := max(0, int(time.Since(start).Seconds()))
		return fmt.Sprintf("%02d:%02d", d/60, d%60)
	}
	value := ui.NewSignal(label())
	var stop func()
	var tick func()
	tick = func() { value.Set(label()); stop = w.ui.After(time.Second, tick) }
	stop = w.ui.After(time.Second, tick)
	ui.OnCleanup(func() { stop() })
	ui.Text(value).Style(muted)
}

type member struct {
	activity
	parent             string
	requests           []client.UsageRecord
	start, end, tokens int64
	path               []string
}

func team(v *client.View, log traceLog, live []activity) []member {
	if v == nil {
		return nil
	}
	execution := v.State.Task.ExecutionID
	if execution == "" {
		execution = v.LastResult.ExecutionID
	}
	if execution == "" {
		return nil
	}
	nodes := map[string]*member{}
	get := func(id string) *member {
		if id == "" {
			id = "lead"
		}
		if nodes[id] == nil {
			nodes[id] = &member{activity: activity{id: id}}
		}
		return nodes[id]
	}
	lead := get("lead")
	lead.name = tr("Lead agent")
	lead.status = v.State.Task.Status
	if lead.status == "idle" {
		lead.status = v.LastResult.Status
	}
	if len(v.Pending) > 0 {
		lead.status = "waiting"
	}
	phase := log.tasks[execution]
	lead.start, lead.end = phase.start, phase.end
	for _, a := range live {
		node := get(a.id)
		if a.id == "lead" {
			a.name = lead.name
			a.status = lead.status
		}
		node.activity = a
	}
	for _, e := range log.notes {
		if e.Execution != execution || e.Agent == "" || e.Kind != "agent_started" && e.Kind != "agent_finished" {
			continue
		}
		n := get(e.Agent)
		if e.Kind == "agent_started" {
			n.start = e.At
			n.end = 0
			n.report = nil
		} else {
			n.end = e.At
			n.report = e.Team
		}
		if e.Status != "" {
			n.status = e.Status
		}
		if e.Model != "" {
			n.model = e.Model
		}
		if e.Role != "" {
			n.role = e.Role
		}
	}
	for _, req := range v.Session.UsageRequests {
		if req.ExecutionID != execution {
			continue
		}
		n := get(req.AgentID)
		if req.Model != "" {
			n.model = req.Model
		}
		n.tokens += req.Usage.Input + req.Usage.Output
		n.requests = append(n.requests, req)
	}
	calls := map[string]*member{}
	for _, e := range v.Entries {
		if e.ExecutionID != execution {
			continue
		}
		if e.Item.Type == "function_call" {
			lead.path = append(lead.path, e.Item.Name)
			if e.Item.Name != "subagent" || e.InvocationID == "" {
				continue
			}
			n := get("lead/" + e.InvocationID)
			var a struct{ Task, Model, Access string }
			if json.Unmarshal([]byte(pretty(e.Item.Arguments)), &a) == nil {
				n.task = a.Task
				if n.model == "" {
					n.model = a.Model
				}
			}
			calls[e.ID] = n
		}
		if e.Item.Type == "function_call_output" {
			if n := calls[e.CallEntryID]; n != nil {
				var res struct{ Text, Model string }
				text := pretty(e.Item.Output)
				if json.Unmarshal([]byte(text), &res) == nil && res.Text != "" {
					n.output = res.Text
					if n.model == "" {
						n.model = res.Model
					}
				} else {
					n.output = text
				}
				if n.status == "" {
					n.status = e.Outcome.Kind
				}
			}
		}
		if e.Item.Role == "assistant" && !e.Narration {
			lead.output = content(e.Item.Content)
			if lead.output == "" {
				lead.output = content(e.Item.Parts)
			}
		}
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]member, 0, len(ids))
	for i, id := range ids {
		n := nodes[id]
		if n.name == "" || n.name == id {
			n.name = fmt.Sprintf(tr("Agent %d"), i)
		}
		if sep := strings.LastIndex(id, "/"); sep > 0 {
			if parent := nodes[id[:sep]]; parent != nil {
				n.parent = parent.name
			}
		}
		if n.report != nil {
			n.path = n.report.Tools
		}
		if n.tools < len(n.path) {
			n.tools = len(n.path)
		}
		out = append(out, *n)
	}
	return out
}

func (w *Window) agents(filter string) {
	w.show(tr("Agent team"), 690, func() { w.agentList(filter) })
}
func (w *Window) agentList(filter string) {
	ui.Row().Style(s.Padding(7, 10), s.Gap(5), s.Align(s.Center)).Children(func() {
		ui.Text(tr("Agent team")).Style(strong, s.Grow(1), ellipsis)
		if w.peer.Local() != nil {
			ui.Button(tr("Isolated task…")).Style(flat, muted).OnClick(w.isolations)
		}
		ui.Button(tr("Trajectory")).Style(flat, muted).OnClick(func() { w.dismiss(); w.showTrace("") })
	})
	ui.ScrollView().Style(s.MaxHeight(440), s.MinHeight(100)).Children(func() {
		ui.Dynamic(func() {
			v := w.view.Get()
			members := team(v, w.studio.trace.log.Get(), w.task.agents.Get())
			if len(members) == 0 {
				ui.Text(tr("No live activity to show")).Style(muted, s.Padding(10))
				return
			}
			for i, n := range members {
				if filter != "" && !strings.Contains(strings.ToLower(n.name+" "+n.id), strings.ToLower(filter)) {
					continue
				}
				depth := strings.Count(n.id, "/")
				ui.Column().Style(s.Padding(11), s.Margin(4, 8, 4, float32(8+min(depth, 5)*14)), s.Gap(6), s.Background(canvas), s.BorderWidth(1), s.BorderColor(line), s.Radius(12)).Children(func() {
					ui.Row().Style(s.Align(s.Center), s.Gap(6)).Children(func() {
						ui.Icon(botIcon).Style(s.Width(15), s.Height(15), s.TextColor(accent))
						ui.Button(n.name).Label(n.name).Style(flat, strong, s.Padding(3, 2), s.Grow(1), s.Justify(s.Start), ellipsis).Tooltip(n.id).OnClick(func() { w.memberDetails(n) })
						ui.Text(tr(n.status)).Style(muted, s.When(n.status == "running", s.TextColor(accent)), s.When(n.status == "failed", s.TextColor(danger)))
						if i > 0 && n.status == "running" && v.State.Task.Status == "running" && w.peer != nil && slices.Contains(w.peer.Hello.Capabilities, "agent.interrupt") {
							execution := v.State.Task.ExecutionID
							ui.Button(tr("Stop")).Style(flat, muted, s.TextColor(danger)).Disabled(w.blocked).OnClick(func() {
								w.confirm(tr("Stop agent"), n.name+"\n"+n.task, tr("Stop"), func() { w.control("agent.interrupt", client.Params{"executionId": execution, "agentId": n.id}) })
							})
						}
					})
					if n.parent != "" {
						ui.Text(tr("Delegated by ") + n.parent).Style(muted)
					}
					stats := []string{n.model, tr(n.role), fmt.Sprintf(tr("%d tools"), n.tools)}
					if n.tokens > 0 {
						stats = append(stats, fmt.Sprintf("%d tokens", n.tokens))
					}
					if n.start > 0 && n.end > n.start {
						stats = append(stats, elapsed(n.end-n.start))
					}
					ui.Text(strings.Trim(strings.Join(stats, " · "), " ·")).Style(muted, ellipsis)
					if n.task != "" {
						ui.Text(n.task).Selectable().Style(s.FontSize(13), s.MaxLines(4))
					}
					if n.detail != "" {
						ui.Text(n.detail).Style(muted, ellipsis)
					}
					if n.report != nil {
						label := fmt.Sprintf(tr("%d changed files"), n.report.Files) + fmt.Sprintf("  +%d  −%d", n.report.Added, n.report.Removed)
						if n.report.Partial {
							label += " · " + tr("Partial results")
						}
						ui.Text(label).Style(muted)
					}
					if len(n.path) > 0 {
						ui.Text(strings.Join(n.path, " → ")).Selectable().Style(muted, s.MaxLines(4))
					}
					if n.output != "" {
						ui.Text(n.output).Selectable().Style(s.MaxLines(6), s.FontSize(13))
						ui.Button(tr("Accept as reference")).Style(flat, muted, s.TextColor(accent)).Disabled(func() bool { return !w.canSubmit() }).OnClick(func() { w.dismiss(); w.addReference(reference{Title: n.name + " · " + n.id, Text: n.output}) })
					}
				})
			}
		})
	})
}

func (w *Window) memberDetails(n member) {
	w.show(n.name, 690, func() {
		ui.Text(n.id).Style(muted, ellipsis).Tooltip(n.id)
		ui.ScrollView().Style(s.MaxHeight(435)).Children(func() {
			if n.task != "" {
				ui.Text(n.task).Selectable().Style(s.Padding(6))
			}
			for i, req := range n.requests {
				ui.Row().Style(s.Align(s.Center), s.Gap(9), s.Padding(8), s.BorderColor(hairline), s.BorderWidth(0, 0, 1, 0)).Children(func() {
					ui.Text(fmt.Sprintf("%02d", i+1)).Style(muted)
					ui.Text(req.Model).Style(strong, ellipsis, s.Grow(1))
					ui.Text(fmt.Sprintf("%d → %d", req.Usage.Input, req.Usage.Output)).Style(muted)
					ui.Text(elapsed(req.Timing.RequestDurationMs)).Style(muted)
					if req.Failed {
						ui.Text(tr("Failed")).Style(muted, s.TextColor(danger))
					}
				})
			}
			for i, name := range n.path {
				ui.Text(fmt.Sprintf("%02d   %s", i+1, name)).Style(muted, s.Padding(4, 8))
			}
			if n.output != "" {
				ui.Text(n.output).Selectable().Style(s.Padding(8), s.FontSize(13))
			}
		})
		ui.Row().Style(s.Gap(8), s.Justify(s.End)).Children(func() {
			ui.Button(tr("Agent team")).OnClick(func() { w.agents("") })
			if n.output != "" {
				ui.PrimaryButton(tr("Accept as reference")).Disabled(w.blocked).OnClick(func() { w.dismiss(); w.addReference(reference{Title: n.name + " · " + n.id, Text: n.output}) })
			}
		})
	})
}
