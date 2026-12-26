package storage

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/tool"
)

const CommandNamespace = "lune.command"

// CommandHeader is the indexed subset of a command document. Output and
// sandbox details must be looked up by ID before recovery or mutation.
type CommandHeader struct {
	Info       tool.CommandInfo `json:"info"`
	Supervised bool             `json:"supervised,omitempty"`
}

func (h CommandHeader) Valid(session, id string) bool {
	if id == "" || h.Info.SessionID != session || h.Info.ID != id {
		return false
	}
	switch h.Info.Status {
	case tool.CommandRunning, tool.CommandStopping, tool.CommandFailed, tool.CommandSucceeded, tool.CommandCancelled, tool.CommandTimedOut, tool.CommandInterrupted:
		return true
	}
	return false
}

type CommandQuery struct {
	SessionID, ExecutionID, InvocationID string
	ActiveOnly                           bool
}

func (q CommandQuery) Matches(i tool.CommandInfo) bool {
	return q.SessionID == i.SessionID && (q.ExecutionID == "" || q.ExecutionID == i.ExecutionID) &&
		(q.InvocationID == "" || q.InvocationID == i.InvocationID) && (!q.ActiveOnly || i.Status.Active())
}

type CommandIndex interface {
	CommandHeaders(ctx context.Context, query CommandQuery) ([]CommandHeader, error)
	HasReadableCommand(ctx context.Context, sessionID, executionID, agentID string) (bool, error)
}
