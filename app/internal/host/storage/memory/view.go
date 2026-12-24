package memory

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *SessionStore) ReadView(ctx context.Context, id, workspace, runID string) (storage.ViewData, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v storage.ViewData
	if err := ctx.Err(); err != nil {
		return v, err
	}
	saved, ok := s.sessions[id]
	if !ok || saved.Workspace != workspace {
		return v, storage.ErrNotFound
	}
	v.Session = cloneSnap(saved)
	v.Queue = s.queueLocked(id)
	if events := s.events[id]; len(events) > 0 {
		v.Cursor = events[len(events)-1].Cursor
	}
	if cp, ok := s.checkpoints[runID]; ok && !storage.IsTerminal(s.turnResults[commandKey{id, cp.ExecutionID}].Status) {
		cp.Payload = cloneBytes(cp.Payload)
		v.Checkpoint = &cp
		v.Invocations = s.pendingInvocationsLocked(id, cp.ExecutionID)
	}
	return v, nil
}
