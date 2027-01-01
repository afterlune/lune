package workbench

import (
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
	if e.Model != "" {
		a.model = e.Model
	}
	switch e.Kind {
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

func (w *Window) agents(filter string) {
	w.show(tr("Activity"), 620, func() { w.agentList(filter) })
}
func (w *Window) agentList(filter string) {
	ui.ScrollView().Style(s.MaxHeight(405), s.MinHeight(100)).Children(func() {
		ui.Dynamic(func() {
			count := 0
			for _, a := range w.task.agents.Get() {
				if filter != "" && !strings.Contains(strings.ToLower(a.name+" "+a.id), strings.ToLower(filter)) {
					continue
				}
				count++
				ui.Column().Style(s.Padding(12), s.Gap(6)).Children(func() {
					ui.Text(a.name + "  ·  " + a.status).Style(strong)
					ui.Text(fmt.Sprintf(tr("%s  %s  ·  %d tools"), a.role, a.model, a.tools)).Style(muted)
					for _, s := range []string{a.task, a.detail, a.reasoning, a.output} {
						if s != "" {
							ui.Text(s).Selectable()
						}
					}
				})
			}
			if count == 0 {
				ui.Text(tr("No live activity to show")).Style(muted, s.Padding(10))
			}
		})
	})
}
