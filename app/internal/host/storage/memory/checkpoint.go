package memory

import (
	"bytes"
	"context"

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
		if k.runID == id && k.invocationID == execution {
			delete(s.resume, k)
		}
	}
	delete(s.checkpoints, id)
	return nil
}
