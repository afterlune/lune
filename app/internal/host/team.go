package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/afterlune/lune/app/internal/taskdiff"
)

// AgentReport is retained on the parent after the child is cleaned up.
// It contains counters and tool names, never arguments or private model data.
type AgentReport struct {
	Tools   []string `json:"tools,omitempty"`
	Files   int      `json:"files,omitempty"`
	Added   int      `json:"added,omitempty"`
	Removed int      `json:"removed,omitempty"`
	Partial bool     `json:"partial,omitempty"`
}

func (c *Core) delegateEvent(ctx context.Context, l delegation, settings SessionSettings, status TaskStatus) {
	e := Event{Kind: EventAgentStarted, SessionID: l.RootSessionID, ExecutionID: l.RootExecutionID, AgentID: l.AgentID, AgentRole: settings.PermissionMode, ModelProfile: settings.ModelProfile, Status: status}
	if status != TaskRunning {
		e.Kind = EventAgentFinished
		report := &AgentReport{}
		rows, err := c.events.RecentRuntimeEvents(ctx, l.SessionID, 256)
		report.Partial = err != nil || len(rows) == 256
		for _, r := range rows {
			var event Event
			if json.Unmarshal(r.Payload, &event) == nil && event.ExecutionID == l.ExecutionID && event.Kind == EventToolFinished && event.Tool.Name != "" {
				if len(report.Tools) >= 64 || len(event.Tool.Name) > 128 {
					report.Partial = true
					continue
				}
				report.Tools = append(report.Tools, event.Tool.Name)
			}
		}
		cursor := ""
		for {
			p, err := c.invocations.TaskChanges(ctx, l.SessionID, l.ExecutionID, cursor, taskdiff.MaxPage)
			if err != nil {
				report.Partial = true
				break
			}
			for _, f := range p.Files {
				report.Files++
				report.Added += f.Added
				report.Removed += f.Removed
				report.Partial = report.Partial || f.Truncated || f.Omitted != ""
			}
			report.Partial = report.Partial || p.Unverified
			if p.Next == "" {
				break
			}
			if p.Next <= cursor {
				report.Partial = true
				break
			}
			cursor = p.Next
		}
		e.Team = report
	}
	c.emitWithContext(ctx, e)
}

// InterruptAgent cancels only a currently running descendant of this exact
// execution. No child session handle, lease or approval authority is exposed.
func (r *SessionRuntime) InterruptAgent(ctx context.Context, execution, agent string) (bool, error) {
	if r == nil || r.core == nil || ctx == nil || execution == "" || !strings.HasPrefix(agent, "lead/") {
		return false, errors.New("root execution and delegated agent required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c := r.core
	c.mu.Lock()
	root, ok := c.tasks.state(r.sessionID)
	if !ok || root.ExecutionID != execution || root.delegation != nil || c.closing || c.closed {
		c.mu.Unlock()
		return false, nil
	}
	for id, owner := range c.tasks.byID {
		if owner.live == nil {
			continue
		}
		l := owner.live.delegation
		if l == nil || l.RootSessionID != r.sessionID || l.RootExecutionID != execution || l.AgentID != agent || l.SessionID != id || l.ExecutionID != owner.live.ExecutionID {
			continue
		}
		cancel, accepted := c.tasks.interruptRunning(id, l.ExecutionID)
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return accepted, nil
	}
	c.mu.Unlock()
	return false, nil
}
