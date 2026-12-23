package lune

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
)

var ErrCheckpointConflict = errors.New("execution checkpoint changed")

// Record holds the private agent state at a committed execution boundary.
// Revision starts at one. ExecutionID fences a previous turn in the same session.
type Record struct {
	RunID, ExecutionID  string
	PreviousExecutionID string
	Revision            uint64
	Payload             json.RawMessage
}

// ExpectedExecutionID identifies the row to update. Only the first commit
// of a subsequent turn carries PreviousExecutionID, and it must match the
// previous row at the expected revision.
func (r Record) ExpectedExecutionID() string {
	if r.PreviousExecutionID != "" {
		return r.PreviousExecutionID
	}
	return r.ExecutionID
}

// Store commits a step only at the next revision. When consuming a
// reply, the reply and the new state must commit in the same transaction.
type Store interface {
	LoadCheckpoint(context.Context, string) (Record, error)
	SaveCheckpoint(context.Context, Record, *ResumeInput) error
	DeleteCheckpoint(ctx context.Context, runID, executionID string, revision uint64) error
}

// ResumeInput is one durable payload addressed to an exact execution wait.
type ResumeInput struct {
	SessionID    string // Set by ResumeInputs for atomic consumption.
	RunID        string
	InvocationID string
	CallID       string
	Payload      []byte
}

var ErrNotFound = errors.New("checkpoint not found")

// Memory keeps one checkpoint per session. The revision also fences duplicate replies.
type Memory struct {
	mu   sync.Mutex
	rows map[string]Record
}

func (m *Memory) LoadCheckpoint(ctx context.Context, id string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	r, ok := m.rows[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	r.Payload = append(json.RawMessage(nil), r.Payload...)
	return r, nil
}

func (m *Memory) SaveCheckpoint(ctx context.Context, next Record, reply *ResumeInput) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	old, ok := m.rows[next.RunID]
	if next.RunID == "" || next.ExecutionID == "" || next.Revision != old.Revision+1 || (ok && old.ExecutionID != next.ExpectedExecutionID()) || (!ok && next.PreviousExecutionID != "") || !json.Valid(next.Payload) {
		return ErrCheckpointConflict
	}
	if reply != nil && (!ok || reply.RunID != next.RunID) {
		return ErrCheckpointConflict
	}
	if m.rows == nil {
		m.rows = make(map[string]Record)
	}
	next.Payload = append(json.RawMessage(nil), next.Payload...)
	next.PreviousExecutionID = ""
	m.rows[next.RunID] = next
	return nil
}

func (m *Memory) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r, ok := m.rows[id]
	if !ok || execution != r.ExecutionID || revision != r.Revision {
		return ErrCheckpointConflict
	}
	delete(m.rows, id)
	return nil
}
