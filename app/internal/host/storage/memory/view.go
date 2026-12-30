package memory

import (
	"context"
	"encoding/json"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *SessionStore) ReadView(ctx context.Context, id, workspace, runID string, query storage.ViewQuery) (storage.ViewData, error) {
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
	if !query.MetadataOnly {
		v.Session = cloneSnap(saved)
	} else if query.LastOrigin {
		var data struct {
			Origins []storage.Origin `json:"history_origins"`
		}
		if err := json.Unmarshal(saved.Data, &data); err != nil {
			return v, err
		}
		if n := len(data.Origins); n > 0 {
			v.Timeline = &storage.TimelineSlice{LastOrigin: data.Origins[n-1]}
		}
	}
	if query.ResultExecutionID != "" {
		if result, ok := s.turnResults[commandKey{id, query.ResultExecutionID}]; ok {
			v.Result = &result
		}
	}
	v.Queue = s.queueLocked(id)
	if events := s.events[id]; len(events) > 0 {
		v.Cursor = events[len(events)-1].Cursor
	}
	records := s.records[id]
	for i := len(records) - 1; i >= 0; i-- {
		rec := records[i]
		if storage.IsTerminal(rec.Status) && s.turnResults[commandKey{id, rec.ExecutionID}].Status == rec.Status {
			v.LastExecutionID, v.LastStatus = rec.ExecutionID, rec.Status
			break
		}
	}
	if cp, ok := s.checkpoints[runID]; ok && !storage.IsTerminal(s.turnResults[commandKey{id, cp.ExecutionID}].Status) {
		cp.Payload = cloneBytes(cp.Payload)
		if query.MetadataOnly {
			header := storage.CheckpointHeader(cp)
			v.CheckpointHeader = &header
		} else {
			v.Checkpoint = &cp
		}
		v.Invocations = s.pendingInvocationsLocked(id, cp.ExecutionID)
	}
	return v, nil
}

func (s *SessionStore) Header(ctx context.Context, id, workspace string) (*storage.Snapshot, error) {
	return s.Get(ctx, id, workspace)
}

func (s *SessionStore) VisitTranscriptInvocations(ctx context.Context, id, workspace string, visit func(execution, invocation string) bool) error {
	saved, err := s.Get(ctx, id, workspace)
	if err != nil {
		return err
	}
	var data struct {
		Origins []storage.Origin `json:"history_origins"`
	}
	if err := json.Unmarshal(saved.Data, &data); err != nil {
		return err
	}
	for i := len(data.Origins) - 1; i >= 0; i-- {
		origin := data.Origins[i]
		if origin.InvocationID != "" && origin.Count > 0 && !visit(origin.ExecutionID, origin.InvocationID) {
			break
		}
	}
	return ctx.Err()
}
