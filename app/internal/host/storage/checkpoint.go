package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune"
)

var ErrCheckpointNotFound = errors.Join(ErrNotFound, lune.ErrNotFound)
var ErrCheckpointConflict = lune.ErrCheckpointConflict

type Checkpoint = lune.Record

// CheckpointHeader may omit conversation pages. It cannot be used to resume execution.
type CheckpointHeader Checkpoint
type CheckpointStore = lune.Store
type ResumeInput = lune.ResumeInput

// HistoryPrefix identifies a retained range. A session prefix carries its
// digest. Later checkpoints are fenced by the expected execution and revision.
type HistoryPrefix struct {
	Count  int
	Digest []byte
}

type ConversationPrefix struct{ Transcript, Context HistoryPrefix }

// ConversationDelta replaces everything after each retained prefix. Origin
// offsets are absolute and describe only newly appended transcript items.
type ConversationDelta struct {
	SessionID           string
	Prefix              ConversationPrefix
	Transcript, Context json.RawMessage
	Origins             []Origin
}

// ConversationStore persists a compact checkpoint and its conversation in
// the same transaction. A terminal turn may reference the committed revision.
type ConversationStore interface {
	// Execution reads may omit the immutable display transcript. Prefix then
	// identifies its absolute end, independent of model context length.
	ExecutionSession(context.Context, string, string) (*Snapshot, error)
	// ForkTranscript shares immutable display pages at the expected source
	// version. All other fields come from the newly prepared session.
	ForkTranscript(context.Context, string, time.Time, Snapshot) (json.RawMessage, []Origin, error)
	ExecutionCheckpoint(context.Context, string) (Checkpoint, HistoryPrefix, error)
	SaveConversationCheckpoint(context.Context, Checkpoint, ConversationDelta, *ResumeInput) error
	LoadCheckpointHeader(context.Context, string) (CheckpointHeader, error)
	CheckpointIdentity(context.Context, string) (CheckpointRef, error)
}
