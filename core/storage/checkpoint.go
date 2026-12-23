package storage

import (
	"context"
	"encoding/json"
	"errors"
)

var ErrCheckpointConflict = errors.New("execution checkpoint changed")
var ErrCheckpointUpgradeRequired = errors.New("incompatible checkpoint: finish or discard the pending task with its original version")

// Checkpoint holds the private agent state at a committed execution boundary.
// Revision starts at one. ExecutionID fences a previous turn in the same session.
type Checkpoint struct {
	RunID, ExecutionID string
	Revision           uint64
	Payload            json.RawMessage
}

// CheckpointStore commits a step only at the next revision. When consuming a
// reply, the reply and the new state must commit in the same transaction.
type CheckpointStore interface {
	LoadCheckpoint(context.Context, string) (Checkpoint, error)
	SaveCheckpoint(context.Context, Checkpoint, *ResumeInput) error
	DeleteCheckpoint(ctx context.Context, runID, executionID string, revision uint64) error
}
