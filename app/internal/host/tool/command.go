package tool

import (
	"context"
	"errors"
	"time"
)

// CommandOptions bounds Core-managed commands. Timeout is the default for
// task-scoped commands and the maximum for explicit command timeouts.
type CommandOptions struct {
	// WorkerRoot is private host state for reconnectable commands. When set,
	// the executor must provide an independent worker launcher.
	WorkerRoot    string
	Timeout       time.Duration
	MaxConcurrent int
}

type CommandStatus string

const (
	CommandRunning     CommandStatus = "running"
	CommandStopping    CommandStatus = "stopping"
	CommandSucceeded   CommandStatus = "succeeded"
	CommandFailed      CommandStatus = "failed"
	CommandCancelled   CommandStatus = "cancelled"
	CommandTimedOut    CommandStatus = "timed_out"
	CommandInterrupted CommandStatus = "interrupted"
)

// TerminalCommandStatus classifies one executor return. Capture ctx.Err()
// before draining output or waiting for locks so late cancellation cannot
// rewrite a completed process. A missing exit is never proof of success.
func TerminalCommandStatus(ctxErr, runErr error, exit *int) CommandStatus {
	switch {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return CommandTimedOut
	case ctxErr != nil:
		return CommandCancelled
	case errors.Is(runErr, ErrOutcomeUnknown):
		return CommandInterrupted
	case runErr != nil:
		return CommandFailed
	case exit == nil:
		return CommandInterrupted
	case *exit != 0:
		return CommandFailed
	default:
		return CommandSucceeded
	}
}

func (s CommandStatus) Active() bool { return s == CommandRunning || s == CommandStopping }

// Failed includes processes that exited unsuccessfully even if the host
// delivered the command result without a transport error.
func (s CommandStatus) Failed(exit *int) bool {
	return exit != nil && *exit != 0 || s == CommandFailed || s == CommandTimedOut || s == CommandCancelled || s == CommandInterrupted
}

type CommandInfo struct {
	Command      string        `json:"command_text"`
	ID           string        `json:"id"`
	SessionID    string        `json:"session_id"`
	ExecutionID  string        `json:"execution_id"`
	AgentID      string        `json:"agent_id"`
	InvocationID string        `json:"invocation_id"`
	TaskID       string        `json:"task_id,omitempty"`
	Background   bool          `json:"background,omitempty"`
	Status       CommandStatus `json:"status"`
	StartedAt    time.Time     `json:"started_at"`
	FinishedAt   time.Time     `json:"finished_at,omitempty"`
	ExitCode     *int          `json:"exit_code,omitempty"`
}

// ReadableBy permits session-wide access only for background services.
// A host omitting execution and agent may inspect the whole session.
func (i CommandInfo) ReadableBy(session, execution, agent string) bool {
	return i.SessionID == session && (i.Background || (execution == "" || i.ExecutionID == execution) && (agent == "" || i.AgentID == agent))
}

// Cursor and NextCursor count process bytes, even when invalid UTF-8 is
// replaced in Output. Clipped marks a model budget cut. Truncated means
// some raw output was lost. Terminals return screen revisions instead.
type CommandOutput struct {
	Screen          *TerminalScreen `json:"screen,omitempty"`
	SourceBytes     []byte          `json:"-"`
	NetworkDisabled bool            `json:"network_disabled,omitempty"`
	Command         CommandInfo     `json:"command"`
	Output          string          `json:"output"`
	Cursor          int64           `json:"cursor"`
	NextCursor      int64           `json:"next_cursor"`
	EndCursor       int64           `json:"end_cursor"`
	Clipped         bool            `json:"clipped,omitempty"`
	Truncated       bool            `json:"truncated,omitempty"`
	Error           string          `json:"error,omitempty"`
}

// The call already carries the command text. Only include an identifier
// when the model can use it to control the process or read another page.
type commandPage struct {
	Screen  *TerminalScreen `json:"screen,omitempty"`
	Command struct {
		ID         string        `json:"id,omitempty"`
		Status     CommandStatus `json:"status"`
		Background bool          `json:"background,omitempty"`
		ExitCode   *int          `json:"exit_code,omitempty"`
	} `json:"command"`
	Output          string `json:"output"`
	Error           string `json:"error,omitempty"`
	NetworkDisabled bool   `json:"network_disabled,omitempty"`
	Clipped         bool   `json:"clipped,omitempty"`
	Truncated       bool   `json:"truncated,omitempty"`
	Cursor          int64  `json:"cursor,omitempty"`
	NextCursor      int64  `json:"next_cursor,omitempty"`
	EndCursor       int64  `json:"end_cursor,omitempty"`
}

type CommandReadOptions struct {
	AfterRevision uint64
	Cursor        int64
	// Wait waits for new output or completion, up to five seconds. Zero polls.
	Wait time.Duration
}

type TerminalSize struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

func (s TerminalSize) Valid() bool {
	return s.Rows >= 2 && s.Rows <= 100 && s.Cols >= 8 && s.Cols <= 240 && s.Rows*s.Cols <= 9000
}

type TerminalScreen struct {
	TerminalSize
	Revision  uint64 `json:"revision"`
	X         int    `json:"cursor_x"`
	Y         int    `json:"cursor_y"`
	Alternate bool   `json:"alternate,omitempty"`
	Text      string `json:"text,omitempty"`
}
