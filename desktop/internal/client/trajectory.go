package client

import (
	"context"
	"errors"
)

type AgentReport struct {
	Tools                 []string
	Files, Added, Removed int
	Partial               bool
}
type TraceEvent struct {
	Model, Role                                      string
	Team                                             *AgentReport
	Kind, Execution, Invocation, Agent, Name, Status string
	At, Duration                                     int64
}

func Trajectory(ctx context.Context, c Caller, id string, after, through uint64) ([]TraceEvent, error) {
	var events []TraceEvent
	for after < through {
		var page struct {
			Events []TraceEvent
			Next   uint64
			Done   bool
		}
		if err := c.Call(ctx, "session.trajectory", Params{"sessionId": id, "after": after, "through": through}, &page); err != nil {
			return nil, err
		}
		if page.Next > through || page.Next < after || !page.Done && page.Next == after {
			return nil, errors.New("invalid trajectory cursor")
		}
		events = append(events, page.Events...)
		if page.Done {
			break
		}
		after = page.Next
	}
	return events, nil
}
