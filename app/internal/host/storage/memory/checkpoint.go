package memory

import (
	"bytes"
	"context"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *SessionStore) LoadCheckpoint(ctx context.Context, id string) (storage.Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, ok := s.checkpoints[id]
	if !ok {
		return cp, storage.ErrCheckpointNotFound
	}
	cp.Payload = cloneBytes(cp.Payload)
	return cp, nil
}

func (s *SessionStore) SaveCheckpoint(ctx context.Context, cp storage.Checkpoint, consume *storage.ResumeInput) error {
	return s.saveCheckpoint(ctx, cp, consume, nil)
}

func (s *SessionStore) SaveToolReplyCheckpoint(ctx context.Context, cp storage.Checkpoint, d *storage.ConversationDelta, reply storage.ResumeInput, finish storage.ToolReply) error {
	if d != nil || !finish.Valid() {
		return storage.ErrCheckpointConflict
	}
	return s.saveCheckpoint(ctx, cp, &reply, &finish)
}

func (s *SessionStore) saveCheckpoint(ctx context.Context, cp storage.Checkpoint, consume *storage.ResumeInput, finish *storage.ToolReply) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	prev, ok := s.checkpoints[cp.RunID]
	if cp.RunID == "" || cp.ExecutionID == "" || cp.Revision != prev.Revision+1 || ok && cp.ExpectedExecutionID() != prev.ExecutionID || !ok && cp.PreviousExecutionID != "" {
		return storage.ErrCheckpointConflict
	}
	if consume != nil {
		reply := s.resume[resumeKey{consume.SessionID, cp.RunID, consume.InvocationID, consume.CallID}]
		if consume.RunID != cp.RunID || reply == nil || reply.consumed || !bytes.Equal(reply.input.Payload, consume.Payload) {
			return storage.ErrCheckpointConflict
		}
		if finish != nil {
			key := invocationKey{cp.RunID, finish.InvocationID}
			row, ok := s.invocations[key]
			if !ok || row.SessionID != consume.SessionID || row.ExecutionID != cp.ExecutionID || !bytes.Equal(row.Output, finish.Previous) || row.Status != storage.ToolInvocationWaiting {
				return storage.ErrCheckpointConflict
			}
			row.Status, row.Output, row.UpdatedAt = storage.ToolInvocationCompleted, cloneRaw(finish.Output), time.Now()
			s.invocations[key] = row
			s.appendEventLocked(row.SessionID, finish.Event, row.UpdatedAt)
		}
		reply.consumed = true
		reply.input.Payload = nil
	}
	cp.Payload = cloneBytes(cp.Payload)
	cp.PreviousExecutionID = ""
	s.checkpoints[cp.RunID] = cp
	return nil
}

func (s *SessionStore) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	cp, ok := s.checkpoints[id]
	if !ok || cp.ExecutionID != execution || cp.Revision != revision {
		return storage.ErrCheckpointConflict
	}
	for k := range s.resume {
		if k.runID == id {
			delete(s.resume, k)
		}
	}
	delete(s.checkpoints, id)
	return nil
}
