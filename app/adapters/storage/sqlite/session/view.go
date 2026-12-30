package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) ReadView(ctx context.Context, id, workspace, runID string, query storage.ViewQuery) (storage.ViewData, error) {
	var v storage.ViewData
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	var updated int64
	v.Session.ID, v.Session.Workspace = id, workspace
	var data []byte
	err = tx.QueryRowContext(ctx, "SELECT updated_at,data FROM sessions WHERE id=? AND workspace=?", id, workspace).Scan(&updated, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return v, storage.ErrNotFound
	}
	if err != nil {
		return v, err
	}
	v.Session.UpdatedAt = time.Unix(0, updated)
	v.Session.Data = data
	if query.ResultExecutionID != "" {
		result, found, err := readTurnResult(ctx, tx, id, query.ResultExecutionID)
		if err != nil {
			return v, err
		}
		if found {
			v.Result = &result
		}
	}
	if v.Queue, err = readQueue(ctx, tx, id); err != nil {
		return v, err
	}
	if err = tx.QueryRowContext(ctx, "SELECT coalesce(MAX(id),0) FROM runtime_events WHERE session_id=?", id).Scan(&v.Cursor); err != nil {
		return v, err
	}
	// The journal orders commits even when wall-clock timestamps coincide.
	err = tx.QueryRowContext(ctx, `SELECT r.execution_id,r.status FROM execution_log l
 JOIN turn_results r ON r.session_id=l.session_id AND r.execution_id=l.execution_id AND r.status=l.status
 WHERE l.session_id=? AND r.status <> 'paused' ORDER BY l.seq DESC LIMIT 1`, id).Scan(&v.LastExecutionID, &v.LastStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}
	if query.MetadataOnly && query.LastOrigin {
		v.Timeline, err = readTimeline(ctx, tx, id, sessionHistory(id), query)
		if err != nil {
			return v, err
		}
	}
	cp := storage.Checkpoint{RunID: runID}
	err = tx.QueryRowContext(ctx, `SELECT c.execution_id,c.revision,c.payload FROM execution_checkpoints c WHERE c.run_id=?
 AND NOT EXISTS (SELECT 1 FROM turn_results t WHERE t.session_id=? AND t.execution_id=c.execution_id AND t.status <> 'paused')`, runID, id).Scan(&cp.ExecutionID, &cp.Revision, &cp.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		if query.MetadataOnly {
			return v, nil
		}
		if query.Delta {
			v.Timeline, err = readTimeline(ctx, tx, id, sessionHistory(id), query)
			if err != nil || v.Timeline != nil {
				return v, err
			}
		}
		v.Session.Data, err = sessionHistory(id).unpack(ctx, tx, data)
		return v, err
	}
	if err != nil {
		return v, err
	}
	if query.Delta && !query.MetadataOnly {
		var envelope struct{ Completed bool }
		if err = json.Unmarshal(cp.Payload, &envelope); err != nil {
			return v, err
		}
		if !envelope.Completed {
			v.Timeline, err = readTimeline(ctx, tx, id, checkpointHistory(runID), query)
			if err != nil {
				return v, err
			}
		}
	}
	if query.MetadataOnly || v.Timeline != nil {
		header := storage.CheckpointHeader(cp)
		v.CheckpointHeader = &header
	} else {
		v.Session.Data, err = sessionHistory(id).unpack(ctx, tx, data)
		if err != nil {
			return v, err
		}
		if err = transformCheckpoint(ctx, tx, &cp, false); err != nil {
			return v, err
		}
		v.Checkpoint = &cp
	}
	v.Invocations, err = pendingInvocations(ctx, tx, id, cp.ExecutionID)
	return v, err
}

// Header includes identity and delegation but never materializes history pages.
func (s *Store) Header(ctx context.Context, id, workspace string) (*storage.Snapshot, error) {
	v := storage.Snapshot{ID: id, Workspace: workspace}
	var updated int64
	var raw []byte
	err := s.db.QueryRowContext(ctx, "SELECT updated_at,data FROM sessions WHERE id=? AND workspace=?", id, workspace).Scan(&updated, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.UpdatedAt = time.Unix(0, updated)
	v.Data = raw
	return &v, nil
}
