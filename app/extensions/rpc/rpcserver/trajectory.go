package rpcserver

import (
	"encoding/json"
	"errors"
	core "github.com/afterlune/lune/app/internal/host"
)

// Project only timing and correlation metadata. Message bodies come from the
// retained session view, never from the event journal after a rewind.
type trajectoryEvent struct {
	Team       *core.AgentReport `json:"team,omitempty"`
	Model      string            `json:"model,omitempty"`
	Role       string            `json:"role,omitempty"`
	Kind       core.EventKind    `json:"kind"`
	Execution  string            `json:"execution"`
	At         int64             `json:"at"`
	Invocation string            `json:"invocation,omitempty"`
	Agent      string            `json:"agent,omitempty"`
	Name       string            `json:"name,omitempty"`
	Status     string            `json:"status,omitempty"`
	Duration   int64             `json:"duration,omitempty"`
}
type trajectoryPage struct {
	Events []trajectoryEvent `json:"events"`
	Next   int64             `json:"next"`
	Done   bool              `json:"done"`
}

func (c *connection) trajectory(raw json.RawMessage) (any, *rpcError) {
	var p struct {
		SessionID string `json:"sessionId"`
		After     int64  `json:"after"`
		Through   int64  `json:"through"`
	}
	if err := c.readParams(raw, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" || p.After < 0 || p.Through <= p.After {
		return nil, &rpcError{Code: -32602, Message: "invalid trajectory range"}
	}
	return c.withDormantRuntime(c.ctx, p.SessionID, func(rt *core.SessionRuntime) (any, error) {
		const limit = 256
		rows, err := c.server.core.RuntimeEventsAfter(c.ctx, rt.SessionID(), p.After, limit)
		if err != nil {
			return nil, err
		}
		out := trajectoryPage{Next: p.After, Done: len(rows) < limit}
		for _, r := range rows {
			if r.Cursor > p.Through {
				out.Done = true
				break
			}
			out.Next = r.Cursor
			var e core.Event
			if json.Unmarshal(r.Payload, &e) != nil {
				return nil, errors.New("invalid session event")
			}
			switch e.Kind {
			case core.EventTaskStarted, core.EventTaskFinished, core.EventTaskDiscarded, core.EventAgentStarted, core.EventAgentFinished, core.EventToolStarted, core.EventToolFinished, core.EventToolSkipped, core.EventContextCompaction:
			default:
				continue
			}
			ev := trajectoryEvent{Team: e.Team, Model: e.ModelProfile, Role: e.AgentRole, Kind: e.Kind, Execution: e.ExecutionID, At: r.CreatedAt.UnixMilli(), Agent: e.AgentID, Status: string(e.Status)}
			if e.Tool.InvocationID != "" {
				ev.Invocation = e.Tool.InvocationID
				ev.Duration = e.Tool.Duration.Milliseconds()
				ev.Name = e.Tool.Name
				if e.Tool.Outcome != "" {
					ev.Status = e.Tool.Outcome
				}
			}
			if e.Compaction != nil {
				ev.Status = string(e.Compaction.Stage)
			}
			out.Events = append(out.Events, ev)
		}
		out.Done = out.Done || out.Next == p.Through
		return out, nil
	})
}
