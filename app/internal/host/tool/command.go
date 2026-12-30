package tool

import (
	"context"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/commandlog"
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

// CommandRange is a half-open interval of original process bytes.
type CommandRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// A nil Match means there was no match in the retained ranges at or after
// the requested cursor. Next locates the following hit, even if it overlaps.
type CommandSearch struct {
	Match *CommandRange `json:"match"`
	Next  int64         `json:"next,omitempty"`
}

// Cursor and NextCursor count process bytes, even when invalid UTF-8 is
// replaced in Output. Clipped marks a model budget cut. Truncated means
// some raw output was lost. Terminals return screen revisions instead.
type CommandOutput struct {
	Search      *CommandSearch  `json:"search,omitempty"`
	Screen      *TerminalScreen `json:"screen,omitempty"`
	SourceBytes []byte          `json:"-"`
	// PreviewTail is the end of the same snapshot, not part of the cursor page.
	PreviewTail     []byte        `json:"-"`
	Gap             *CommandRange `json:"gap,omitempty"`
	NetworkDisabled bool          `json:"network_disabled,omitempty"`
	Command         CommandInfo   `json:"command"`
	Output          string        `json:"output"`
	Cursor          int64         `json:"cursor"`
	NextCursor      int64         `json:"next_cursor"`
	EndCursor       int64         `json:"end_cursor"`
	Clipped         bool          `json:"clipped,omitempty"`
	Truncated       bool          `json:"truncated,omitempty"`
	Error           string        `json:"error,omitempty"`
}

type CommandReadOptions struct {
	// Find selects one literal match in a snapshot, starting at Cursor.
	Find          string
	AfterRevision uint64
	// Tail returns the last page of this snapshot. It excludes a partial live rune.
	Tail bool
	// TailLines asks a human log viewer for lines from one retained tail.
	// Zero keeps the ordinary byte page. Unavailable to model calls.
	TailLines int
	// LimitBytes bounds the contiguous raw bytes read. Zero uses the full page.
	LimitBytes int
	Cursor     int64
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

// ValidCommandSnapshot distinguishes byte offsets from terminal revisions.
func ValidCommandSnapshot(head, tail []byte, end int64, screen *TerminalScreen) bool {
	if screen != nil {
		return end >= 0 && uint64(end) == screen.Revision && len(head)+len(tail) == 0
	}
	return commandlog.Valid(head, tail, end)
}
