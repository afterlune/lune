package workbench

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Index each page once. Chat summaries and trajectory rows must agree even
// when an execution resumes after a pause and receives another start event.
type taskTiming struct {
	start, end int64
	status     string
}

type callKey struct{ execution, invocation string }
type traceLog struct {
	tasks map[string]taskTiming
	tools map[callKey]client.TraceEvent
	notes []client.TraceEvent
}

func (log *traceLog) appendPage(events []client.TraceEvent) {
	for _, e := range events {
		switch e.Kind {
		case "task_started", "task_finished", "task_discarded":
			if log.tasks == nil {
				log.tasks = make(map[string]taskTiming)
			}
			task := log.tasks[e.Execution]
			if e.Kind == "task_started" {
				if task.start == 0 {
					task.start = e.At
				}
				task.end, task.status = 0, "running"
			} else {
				task.end, task.status = e.At, e.Status
			}
			log.tasks[e.Execution] = task
		case "tool_finished", "tool_skipped":
			if e.Invocation == "" {
				continue
			}
			if log.tools == nil {
				log.tools = make(map[callKey]client.TraceEvent)
			}
			log.tools[callKey{e.Execution, e.Invocation}] = e
		case "context_compaction", "agent_started", "agent_finished":
			log.notes = append(log.notes, e)
		}
	}
}

type traceState struct {
	folded, details       *ui.Signal[map[string]bool]
	log                   *ui.Signal[traceLog]
	cursor                uint64
	loading               bool
	query, focus, problem *ui.Signal[string]
	scale                 *ui.Signal[traceScale]
	anchor                string
}

func newTrace() traceState {
	return traceState{folded: ui.NewSignalFunc(map[string]bool{}, nil), details: ui.NewSignalFunc(map[string]bool{}, nil), log: ui.NewSignalFunc(traceLog{}, nil), query: ui.NewSignal(""), focus: ui.NewSignal(""), problem: ui.NewSignal(""), scale: ui.NewSignal(wallTime)}
}
func (t *traceState) reset() {
	t.anchor = ""
	t.log.Set(traceLog{})
	t.folded.Set(map[string]bool{})
	t.details.Set(map[string]bool{})
	t.cursor = 0
	t.loading = false
	t.focus.Set("")
	t.query.Set("")
	t.problem.Set("")
}

func (w *Window) refreshTrace() {
	t := &w.studio.trace
	v, peer, ctx := w.view.Peek(), w.peer, w.session
	if w.status.Peek() == "In use" || v == nil || peer == nil || ctx == nil || ctx.Err() != nil || v.Session.ID != w.selected.Peek() || v.Cursor <= t.cursor || t.loading || !slices.Contains(peer.Hello.Capabilities, "session.trajectory") {
		return
	}
	after := t.cursor
	t.loading = true
	go func() {
		events, err := client.Trajectory(ctx, peer, v.Session.ID, after, v.Cursor)
		w.post(ctx, func() {
			t.loading = false
			if err != nil {
				t.problem.Set(err.Error())
				return
			}
			t.problem.Set("")
			t.cursor = v.Cursor
			if len(events) > 0 {
				log := t.log.Peek()
				log.appendPage(events)
				t.log.Set(log)
			}
			w.refreshTrace()
		})
	}()
}

type step struct {
	body                                               *ui.Signal[string]
	category                                           string
	id, key, kind, title, detail, status, model, usage string
	at, ms                                             int64
	depth                                              int
}
type turn struct {
	id, key string
	steps   []step
	taskTiming
}

// Bind streaming text to the visible row. The list only needs to track
// changes to individual bodies when filtering by their contents.
func (a step) caption() string {
	if a.body != nil {
		return a.body.Get()
	}
	return a.title
}
func (a step) description() string {
	if a.body != nil {
		return a.body.Get()
	}
	return a.detail
}
func (a step) matches(q string) bool {
	for _, text := range []string{a.kind, a.caption(), a.model, a.detail, a.status, a.usage} {
		if strings.Contains(strings.ToLower(text), q) {
			return true
		}
	}
	return false
}

func (t taskTiming) duration() int64 {
	if t.start == 0 {
		return 0
	}
	return max(0, t.end-t.start)
}
func elapsed(ms int64) string {
	if ms <= 0 {
		return tr("Not recorded")
	}
	return (time.Duration(ms) * time.Millisecond).Round(time.Millisecond).String()
}

// Join by stable identities, never by the provider's reusable call ID or
// proximity in the event stream. Only retained entries supply message bodies.
func projectTrace(rows []*message, v *client.View, log traceLog) []turn {
	if v == nil {
		return nil
	}
	var turns []turn
	index := map[string]int{}
	lookup := func(id string) *turn {
		if i, ok := index[id]; ok {
			return &turns[i]
		}
		index[id] = len(turns)
		turns = append(turns, turn{id: id, taskTiming: log.tasks[id]})
		return &turns[len(turns)-1]
	}
	calls := map[string]string{}
	callStreams := map[string]string{}
	for _, e := range v.Entries {
		if e.ID != "" {
			calls[e.ID] = e.InvocationID
			callStreams[e.ID] = e.StreamID
		}
	}
	used := map[string]bool{}
	requests := map[string][]step{}
	type requestRef struct{ stream, execution string }
	var order []requestRef
	for i, u := range v.Session.UsageRequests {
		stream := fmt.Sprintf("%s:reply:%s:%d", u.ExecutionID, u.RequestID, max(1, u.Attempt))
		t := u.Timing
		a := step{category: "Model requests", id: fmt.Sprintf("request/%d", i), kind: tr("Request"), title: u.Purpose, model: u.Model, at: t.StartedAtMs, ms: t.RequestDurationMs, depth: 1}
		switch u.Purpose {
		case "main":
			a.title = tr("Primary request")
		case "compaction":
			a.title = tr("Context compaction")
		}
		if u.Failed {
			a.status = tr("Failed")
		}
		if u.AgentID == "lead" {
			a.title = tr("Lead agent") + " · " + a.title
		} else if u.AgentID != "" {
			a.title = strings.TrimSpace(a.title + " " + u.AgentID)
			a.depth = 2
			a.category = "Agent details"
		}
		if u.Available {
			a.usage = fmt.Sprintf("%d → %d", u.Usage.Input, u.Usage.Output)
		} else {
			a.usage = tr("Not recorded")
		}
		a.detail = u.Provider + " · " + u.Model + "  " + u.Effort
		if t.TTFTMs != nil {
			a.detail += fmt.Sprintf("\n%s %d ms", tr("First token"), *t.TTFTMs)
		}
		if t.GenerationDurationMs > 0 {
			a.detail += fmt.Sprintf("\n%.1f tok/s", t.GenerationTokens*1000/float64(t.GenerationDurationMs))
		}
		if _, ok := requests[stream]; !ok {
			order = append(order, requestRef{stream, u.ExecutionID})
		}
		requests[stream] = append(requests[stream], a)
	}
	addRequest := func(t *turn, stream, key string) {
		if used[stream] {
			return
		}
		used[stream] = true
		for _, a := range requests[stream] {
			a.key = key
			t.steps = append(t.steps, a)
		}
	}
	var imported string
	for _, m := range rows {
		id := m.execution
		if id == "" {
			if imported == "" || m.role == "user" {
				imported = "import/" + m.key
			}
			id = imported
		} else {
			imported = ""
		}
		t := lookup(id)
		if t.key == "" {
			t.key = m.key
		}
		if m.streamID != "" {
			addRequest(t, m.streamID, m.key)
		}
		if m.text != nil {
			role := map[string]string{"user": "User", "assistant": "Assistant", "reasoning": "Reasoning"}[m.role]
			if role == "" {
				role = "Message"
			}
			t.steps = append(t.steps, step{category: "Messages", id: "message/" + m.key, key: m.key, kind: tr(role), body: m.text, depth: 1})
		}
		for _, c := range m.tools {
			if stream := callStreams[c.id]; stream != "" {
				addRequest(t, stream, m.key)
			}
			ev := log.tools[callKey{m.execution, calls[c.id]}]
			a := step{category: "Tool inputs and outputs", id: "tool/" + c.id, key: m.key, kind: tr("Tool"), title: c.name, status: c.outcome, detail: c.args + "\n" + c.output, depth: 2, ms: ev.Duration}
			if ev.At > 0 {
				a.at = ev.At - ev.Duration
			}
			t.steps = append(t.steps, a)
		}
	}
	for _, ref := range order {
		if used[ref.stream] {
			continue
		}
		// A failed request or a subagent may have no main transcript entry.
		if n, ok := index[ref.execution]; ok {
			t := &turns[n]
			addRequest(t, ref.stream, t.key)
		}
	}
	for i, e := range log.notes {
		if n, ok := index[e.Execution]; ok {
			t := &turns[n]
			kind := map[string]string{"agent_started": "Agent started", "agent_finished": "Agent finished", "context_compaction": "Context compaction"}[e.Kind]
			a := step{category: "Agent details", id: fmt.Sprint("event/", i), key: t.key, kind: tr(kind), title: e.Agent, status: e.Status, at: e.At, model: e.Model, depth: 2}
			if e.Kind == "context_compaction" {
				a.category = "Model requests"
			}
			if e.Team != nil {
				a.detail = fmt.Sprintf("%s  ·  +%d −%d\n%s", fmt.Sprintf(tr("%d changed files"), e.Team.Files), e.Team.Added, e.Team.Removed, strings.Join(e.Team.Tools, " → "))
			}
			t.steps = append(t.steps, a)
		}
	}
	return turns
}
func (w *Window) trajectoryView() {
	t := &w.studio.trace
	detail := t.details
	// Searching temporarily reveals matching turns without changing the
	// conversation's normal expansion state.
	filtered := ui.NewSignalFunc(map[string]bool{}, nil)
	folds := func() *ui.Signal[map[string]bool] {
		if t.query.Get() != "" || t.focus.Get() != "" {
			return filtered
		}
		return t.folded
	}
	turns := ui.NewMemoFunc(func() []turn { return projectTrace(w.rows.Get(), w.view.Get(), t.log.Get()) }, nil)
	wide := func() bool { return w.size.Get().Width > 1180 && w.panel.Get() == "" }
	ui.Column().Style(fill, s.Padding(10, 16), s.Gap(8)).Children(func() {
		ui.Row().Style(s.Align(s.Center), s.Gap(6), s.Overflow(s.ScrollX)).Children(func() {
			search := ui.SearchField(t.query)
			search.Placeholder(tr("Search trajectory")).Label(tr("Search trajectory")).Style(field, s.Grow(1), s.MinWidth(174))
			ui.Shortcut(ui.Cmd, ui.KeyF, func() {
				if w.findInPanel() {
					return
				}
				search.Focus()
				search.SetTextSelection(0, len([]rune(t.query.Peek())))
			})
			ui.Button(func() string { return t.scale.Get().label() }).Label(tr("Timeline scale")).Style(flat, muted).Menu(func(m *ui.Menu) {
				for _, scale := range []traceScale{wallTime, activeTime, equalWidth} {
					m.Item(scale.label()).Checked(t.scale.Peek() == scale).OnClick(func() { t.scale.Set(scale) })
				}
			})
			menuIcon(tr("Step details"), moreIcon, func(m *ui.Menu) {
				for _, name := range []string{"Messages", "Model requests", "Tool inputs and outputs", "Agent details"} {
					var ids []string
					expanded := true
					for _, r := range turns.Peek() {
						for _, a := range r.steps {
							if a.category == name {
								ids = append(ids, a.id)
								expanded = expanded && detail.Peek()[a.id]
							}
						}
					}
					m.Item(tr(name)).Disabled(len(ids) == 0).Checked(len(ids) > 0 && expanded).OnClick(func() {
						next := maps.Clone(detail.Peek())
						for _, id := range ids {
							if expanded {
								delete(next, id)
							} else {
								next[id] = true
							}
						}
						detail.Set(next)
					})
				}
			}).Style(s.Width(26))
			ui.Button(tr("Collapse all")).Style(flat, muted).OnClick(func() {
				next := map[string]bool{}
				for _, r := range turns.Get() {
					next[r.id] = true
				}
				folds().Set(next)
				detail.Set(map[string]bool{})
			})
			ui.Button(tr("Expand all")).Style(flat, muted).OnClick(func() {
				folds().Set(map[string]bool{})
				expanded := map[string]bool{}
				for _, turn := range turns.Get() {
					for _, step := range turn.steps {
						expanded[step.id] = true
					}
				}
				detail.Set(expanded)
			})
		})
		ui.Show(func() bool { return t.problem.Get() != "" }, func() { ui.Button(tr("Retry")).OnClick(w.refreshTrace).Tooltip(t.problem) })
		type lineItem struct {
			step
			bar      traceBar
			active   int64
			parent   string
			expanded bool
		}
		lines := ui.NewMemoFunc(func() []lineItem {
			q := strings.ToLower(t.query.Get())
			var lines []lineItem
			for i, r := range turns.Get() {
				focus := t.focus.Get()
				if focus != "" && !slices.ContainsFunc(r.steps, func(a step) bool { return a.key == focus }) {
					continue
				}
				header := len(lines)
				bars, active := r.timeline(t.scale.Get())
				closed := folds().Get()[r.id]
				lines = append(lines, lineItem{step: step{id: "turn/" + r.id, key: r.key, title: fmt.Sprintf(tr("Turn %d"), i+1), ms: r.duration(), status: r.status}, parent: r.id, active: active, expanded: !closed})
				if closed {
					if q != "" && !slices.ContainsFunc(r.steps, func(a step) bool { return a.matches(q) }) {
						lines = lines[:header]
					}
					continue
				}
				for j, a := range r.steps {
					if q != "" && !a.matches(q) {
						continue
					}
					lines = append(lines, lineItem{step: a, parent: r.id, bar: bars[j], expanded: detail.Get()[a.id]})
				}
				if q != "" && len(lines) == header+1 {
					lines = lines[:header]
				}
			}
			return lines
		}, slices.Equal)
		ui.Show(func() bool { return len(lines.Get()) == 0 }, func() { ui.Text(tr("No matching steps")).Style(muted, s.Padding(16)) })
		ui.Show(wide, func() {
			ui.Row().Style(s.Padding(2, 35, 2, 12), s.Align(s.Center), s.Gap(7), muted).Children(func() {
				ui.Text(tr("Step / Content")).Style(s.Grow(1))
				ui.Text(tr("Model")).Style(s.Width(120))
				ui.Text(tr("Input → Output")).Style(s.Width(116))
				ui.Text(tr("Task status")).Style(s.Width(78))
				ui.Text(tr("Elapsed")).Style(s.Width(82))
			})
		})
		list := ui.List(lines, func(l lineItem) string { return l.id }, func(l lineItem, _ ui.ListRow) {
			ui.Column().Style(s.Grow(1), s.MinWidth(0), s.Padding(3, 0), s.BorderWidth(0, 0, .5, 0), s.BorderColor(hairline), s.When(l.depth == 0, s.Background(side))).Children(func() {
				ui.Row().Style(s.Align(s.Center), s.Gap(3)).Children(func() {
					ui.Button("").Label(func() string { return strings.TrimSpace(l.kind + " " + l.caption()) }).Style(flat, s.Height(34), s.Grow(1), s.MinWidth(0), s.Justify(s.Start), s.Gap(7), s.Padding(0, 6, 0, float32(6+9*l.depth))).OnClick(func() {
						if l.depth == 0 {
							folded := folds()
							f := maps.Clone(folded.Peek())
							f[l.parent] = !f[l.parent]
							folded.Set(f)
							return
						}
						state := maps.Clone(detail.Peek())
						state[l.id] = !state[l.id]
						detail.Set(state)
					}).Children(func() {
						icon := rightIcon
						if l.expanded {
							icon = downIcon
						}
						ui.Icon(icon).Style(s.Width(11), s.Height(11), s.TextColor(quiet))
						if l.kind != "" {
							ui.Text(l.kind).Style(muted)
						}
						ui.Text(l.caption).Style(ellipsis, s.Grow(1), s.FontSize(13), s.When(l.depth == 0, strong)).TooltipTruncated()
						if l.depth == 0 && l.active > 0 {
							ui.Show(wide, func() {
								ui.Text(tr("Active time") + " " + elapsed(l.active)).Style(muted).Tooltip(tr("Overlapping requests and tools count once"))
							})
						}
						ui.Show(wide, func() {
							ui.Text(l.model).Style(muted, ellipsis, s.Width(120)).TooltipTruncated()
							ui.Text(l.usage).Style(muted, s.Width(116), ellipsis)
						})
						ui.Text(tr(l.status)).Style(muted, ellipsis, s.When(wide, s.Width(78)), s.MaxWidth(78), s.When(strings.Contains(l.status, "fail"), s.TextColor(danger)))
						duration := ""
						if l.ms > 0 || l.depth == 0 || l.model != "" || l.kind == tr("Tool") {
							duration = elapsed(l.ms)
						}
						ui.Text(duration).Style(muted, s.When(wide, s.Width(82)))

					})
					if l.depth == 0 && w.peer != nil && !strings.HasPrefix(l.parent, "import/") && slices.Contains(w.peer.Hello.Capabilities, "turn.changes") {
						iconButton(tr("Task changes"), changesIcon, func() { w.showTurnChanges(l.parent, "") }).Style(s.Width(26), s.Height(26))
					}
					iconButton(tr("Show in chat"), diagonalIcon, func() {
						t.anchor = l.id
						if l.category == "Tool inputs and outputs" {
							w.disclosureState(l.key).Set(true)
						}
						w.showChat(l.key)
					}).Style(s.Width(26), s.Height(26))
				})
				if l.bar.span > 0 {
					track := ui.Row().Style(s.Height(4), s.Margin(0, 34, 3, 30), s.Background(soft), s.Radius(2))
					size := track.Size()
					color := accent
					if l.category == "Tool inputs and outputs" {
						color = okColor
					}
					if strings.Contains(l.status, "fail") || l.status == tr("Failed") {
						color = danger
					}
					track.Children(func() {
						width := func(v int64) float32 { return float32(v) / float32(l.bar.span) * size.Get().Width }
						ui.Box().Style(s.Width(func() float32 { return width(l.bar.offset) }))
						ui.Box().Style(s.Width(func() float32 { return width(l.bar.width) }), s.Background(color), s.Radius(2), s.Height(4))
					})
				}
				if l.depth > 0 && l.expanded {
					ui.Column().Style(s.Gap(6), s.Margin(4, 16, 8, 28), s.Padding(12), s.Background(subtle), s.Radius(10)).Children(func() {
						clock := ""
						if l.at > 0 {
							clock = time.UnixMilli(l.at).Local().Format("15:04:05.000")
						}
						if clock != "" || l.usage != "" {
							ui.Text(strings.TrimSpace(clock + "   " + l.usage)).Style(muted)
						}
						ui.Text(l.description).Style(s.FontSize(13)).Selectable()
					})
				}
			})
		}).Style(fill)
		if t.anchor != "" {
			restore := t.anchor
			ui.AfterFrame(func() {
				if restore == "" {
					return
				}
				if i := slices.IndexFunc(lines.Peek(), func(l lineItem) bool { return l.id == restore }); i >= 0 {
					list.ScrollTo(i, s.Start)
				}
				restore = ""
			})
		}
	})
}
