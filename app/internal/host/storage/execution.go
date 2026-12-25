package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RecoverySnapshot reads both journals and their projections at the same
// commit. A nil usage entry resets task totals.
type RecoverySnapshot struct {
	Queue      []QueuedTurn
	Records    []ExecutionRecord
	Terminal   map[string]string // execution ID to committed receipt status
	Usage      []json.RawMessage
	Projection json.RawMessage
}

// ExecutionRecord is a committed change to the durable lifecycle. Active
// denotes a claim, not proof that the worker still owns the session.
type ExecutionRecord struct {
	Sequence            int64
	ExecutionID, Status string
	At                  time.Time
}

// ProjectExecutions rebuilds only lifecycle metadata. It must never dispatch
// tools, resume checkpoints or infer that a previous owner is still running.
func ProjectExecutions(records []ExecutionRecord) (map[string]string, error) {
	states := make(map[string]string)
	var seq int64
	for _, r := range records {
		if r.Sequence <= seq || r.ExecutionID == "" {
			return nil, errors.New("invalid execution log order or identity")
		}
		seq = r.Sequence
		prev := states[r.ExecutionID]
		if IsTerminal(prev) || prev == r.Status || (!IsTerminal(r.Status) && r.Status != QueuedTurnQueued && r.Status != QueuedTurnPaused && r.Status != QueuedTurnActive) {
			return nil, fmt.Errorf("invalid execution transition %q to %q for %q", prev, r.Status, r.ExecutionID)
		}
		states[r.ExecutionID] = r.Status
	}
	return states, nil
}
