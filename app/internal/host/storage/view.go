package storage

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/afterlune/lune/app/internal/host/model"
)

// Origin ties a consecutive range of transcript items to the input, request
// or invocation that produced it. The range locates items, it is not their ID.
type Origin struct {
	Outcome      model.ToolOutcome `json:"outcome,omitzero"`
	Start        int               `json:"start"`
	Count        int               `json:"count"`
	ExecutionID  string            `json:"executionId"`
	InputID      string            `json:"inputId,omitempty"`
	RequestID    string            `json:"requestId,omitempty"`
	Attempt      int               `json:"attempt,omitempty"`
	InvocationID string            `json:"invocationId,omitempty"`
}

// RetainedOrigins keeps only the unchanged prefix on a user-initiated edit.
// Imported items need not have a runtime origin.
func RetainedOrigins(raw, previous, next json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage("null"), nil
	}
	if bytes.Equal(previous, next) {
		return raw, nil
	}
	var origins []Origin
	if err := json.Unmarshal(raw, &origins); err != nil {
		return nil, err
	}
	var oldItems, newItems []json.RawMessage
	if json.Unmarshal(previous, &oldItems) != nil || json.Unmarshal(next, &newItems) != nil {
		return json.RawMessage("null"), nil
	}
	n := 0
	for n < len(oldItems) && n < len(newItems) && bytes.Equal(oldItems[n], newItems[n]) {
		n++
	}
	keep := origins[:0]
	for _, o := range origins {
		if o.Start >= n {
			break
		}
		o.Count = min(o.Count, n-o.Start)
		keep = append(keep, o)
	}
	return json.Marshal(keep)
}

// ViewData is one consistent store read. A terminal receipt fences any
// checkpoint awaiting cleanup. No provider calls or recovery run in this read.
type ViewData struct {
	Result                      *TurnResult
	Timeline                    *TimelineSlice
	Session                     Snapshot
	LastExecutionID, LastStatus string
	Queue                       []QueuedTurn
	Checkpoint                  *Checkpoint
	CheckpointHeader            *CheckpointHeader
	Invocations                 []ToolInvocation
	Cursor                      int64
}

// TimelineSlice contains only the validated suffix. Origins retain their
// absolute positions, including when an item links to an earlier request.
type TimelineSlice struct {
	LastOrigin Origin
	Revision   string
	Start      int
	Items      []json.RawMessage
	Origins    []Origin
}
type ViewQuery struct {
	// LastOrigin includes only the committed timeline tail on a metadata read.
	LastOrigin        bool
	ResultExecutionID string
	MetadataOnly      bool
	Delta             bool
	Since             string
	Offset            int
}

type ViewReader interface {
	// VisitTranscriptInvocations visits committed tool origins without tool
	// bodies. Return false to stop. The visitor must not re-enter the store.
	VisitTranscriptInvocations(ctx context.Context, id, workspace string, visit func(execution, invocation string) bool) error
	// Header preserves ownership and authorization metadata. Conversation fields may be omitted.
	Header(ctx context.Context, id, workspace string) (*Snapshot, error)
	ReadView(ctx context.Context, id, workspace, runID string, query ViewQuery) (ViewData, error)
}
