package client

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

type Session struct {
	Analysis                        *Analysis
	RecoveryDefault, RecoverySource string
	ID, Title, UpdatedAt            string
	Archived, RequiresRebind        bool
	Settings                        SessionSettings
	Roles                           *Roles
	ContextEstimate                 int64
	SessionUsage, TaskUsage         Usage
	AgentUsage                      map[string]Usage
	UsageRequests                   []UsageRecord
	Notice                          string
}
type Task struct {
	ContextWindow, MaxOutputTokens, ReserveOutputTokens int
	Execution                                           struct {
		Recovery string
		Source   string `json:"recovery_source"`
	}
	ExecutionID, TaskID, Status, ModelProfile, Model, Provider, ReasoningEffort string
	Retrying                                                                    bool
}
type QueuedTurn struct {
	QueueID, ExecutionID, Status string
	Position                     int
	Resuming                     bool
}

type Entry struct {
	Outcome struct {
		Kind, CommandStatus string
		ExitCode            *int
	}
	ID, ExecutionID, InputID, StreamID, CallEntryID, InvocationID string
	Narration                                                     bool
	Item                                                          struct {
		Parts                                      json.RawMessage
		IsError                                    bool `json:"is_error"`
		Status                                     string
		Type, Role, Name, Text                     string
		CallID                                     string `json:"call_id"`
		Content, Summary, Arguments, Output, Input json.RawMessage
	}
}
type Draft struct {
	ID, TaskID, ExecutionID, Text string
	Sequence                      int64
}

type View struct {
	Goal              *Goal
	Pending           []Pending
	CompletedSourceID string
	Session           Session
	State             struct {
		Task  Task
		Queue []QueuedTurn
	}
	LastResult              struct{ ExecutionID, Status string }
	Cursor                  uint64
	Draft                   *Draft
	Revision                string
	Entries                 []Entry
	ReplaceFrom, NextOffset int
	Done                    bool
}
type Caller interface {
	Call(context.Context, string, any, any) error
}

// LoadView never publishes a partial page or mutates the installed prefix.
// A revision only has meaning on the subscription that issued it.
func LoadView(ctx context.Context, r Caller, session, subscription string, base *View) (*View, error) {
	return loadView(ctx, r, session, subscription, base, false)
}
func loadView(ctx context.Context, r Caller, session, subscription string, base *View, committed bool) (*View, error) {
	for attempt := 0; ; attempt++ {
		v, err := loadPages(ctx, r, session, subscription, base, committed)
		if err == nil || attempt >= 2 || !strings.Contains(err.Error(), "session view changed while loading") {
			return v, err
		}
		base = nil
	}
}

func loadPages(ctx context.Context, r Caller, session, sub string, base *View, committed bool) (*View, error) {
	params := Params{"sessionId": session}
	if committed {
		params["committedOnly"] = true
	}
	if sub != "" {
		params["subscriptionId"] = sub
	}
	var prefix []Entry
	if base != nil && base.Session.ID == session && sub != "" {
		params["baseRevision"] = base.Revision
		prefix = base.Entries
	}
	v := &View{}
	if err := r.Call(ctx, "session.view", params, v); err != nil {
		return nil, err
	}
	n := v.ReplaceFrom
	if v.Session.ID != session || v.Revision == "" || n < 0 || n > len(prefix) || v.NextOffset != n+len(v.Entries) || (!v.Done && len(v.Entries) == 0) {
		return nil, errors.New("invalid session view")
	}
	if n > 0 {
		v.Entries = append(slices.Clip(prefix[:n]), v.Entries...)
	}
	delete(params, "baseRevision")
	params["revision"] = v.Revision
	for !v.Done {
		params["offset"] = v.NextOffset
		var page View
		if err := r.Call(ctx, "session.view", params, &page); err != nil {
			return nil, err
		}
		if page.Revision != v.Revision {
			return nil, errors.New("session view changed while loading")
		}
		if page.Session.ID != "" && page.Session.ID != session || len(page.Entries) == 0 || page.NextOffset != v.NextOffset+len(page.Entries) {
			return nil, errors.New("invalid session view page")
		}
		v.Entries = append(v.Entries, page.Entries...)
		v.NextOffset, v.Done = page.NextOffset, page.Done
	}
	return v, nil
}

type Changes struct {
	ExecutionID, Status, Next string
	Unverified                bool
	Files                     []File
}
type File struct {
	Path, Kind, Omitted string
	Added, Removed      int
	Truncated           bool
	Lines               []DiffLine
}
type DiffLine struct {
	Kind, Text       string
	OldLine, NewLine int
}

// CommittedHistory reads a saved conversation without taking its execution lease.
func CommittedHistory(ctx context.Context, c Caller, id string) (*View, error) {
	return loadView(ctx, c, id, "", nil, true)
}
