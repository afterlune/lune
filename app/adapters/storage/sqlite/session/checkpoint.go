package session

import (
	"context"
	"database/sql"
	"errors"

	"github.com/afterlune/lune/app/internal/host/storage"
)

const hasLegacyCheckpoints = "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='checkpoints')"

// An older process can add a table after this store opens. Only recheck the
// catalog after a schema change, but never cache individual pending run IDs.
func (s *Store) rejectLegacyCheckpoint(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) error {
	var version int
	if err := q.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
		return err
	}
	legacy := s.legacyCheckpoints
	if version != s.schemaVersion {
		if err := q.QueryRowContext(ctx, hasLegacyCheckpoints).Scan(&legacy); err != nil {
			return err
		}
	}
	if !legacy {
		return nil
	}
	var pending bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM checkpoints WHERE run_id=?)", id).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return storage.ErrCheckpointUpgradeRequired
	}
	return nil
}

func (s *Store) LoadCheckpoint(ctx context.Context, id string) (storage.Checkpoint, error) {
	cp := storage.Checkpoint{RunID: id}
	err := s.db.QueryRowContext(ctx, "SELECT execution_id,revision,payload FROM execution_checkpoints WHERE run_id=?", id).Scan(&cp.ExecutionID, &cp.Revision, &cp.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.rejectLegacyCheckpoint(ctx, s.db, id); err != nil {
			return cp, err
		}
		return cp, storage.ErrNotFound
	}
	return cp, err
}

func checkChanged(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return storage.ErrCheckpointConflict
	}
	return nil
}

func (s *Store) SaveCheckpoint(ctx context.Context, cp storage.Checkpoint, consume *storage.ResumeInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if cp.Revision == 1 {
		// Recheck under the write transaction to close the gap after a miss.
		if err := s.rejectLegacyCheckpoint(ctx, tx, cp.RunID); err != nil {
			return err
		}
		err = checkChanged(tx.ExecContext(ctx, "INSERT INTO execution_checkpoints(run_id,execution_id,revision,payload) VALUES(?,?,1,?) ON CONFLICT DO NOTHING", cp.RunID, cp.ExecutionID, []byte(cp.Payload)))
	} else {
		err = checkChanged(tx.ExecContext(ctx, "UPDATE execution_checkpoints SET revision=?,payload=? WHERE run_id=? AND execution_id=? AND revision=?", cp.Revision, []byte(cp.Payload), cp.RunID, cp.ExecutionID, cp.Revision-1))
	}
	if err != nil {
		return err
	}
	if consume != nil {
		if consume.RunID != cp.RunID {
			return storage.ErrCheckpointConflict
		}
		err = checkChanged(tx.ExecContext(ctx, "UPDATE resume_inputs SET consumed=1,payload=X'' WHERE session_id=? AND run_id=? AND invocation_id=? AND call_id=? AND consumed=0 AND payload=?", consume.SessionID, cp.RunID, consume.InvocationID, consume.CallID, consume.Payload))
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	return checkChanged(s.db.ExecContext(ctx, "DELETE FROM execution_checkpoints WHERE run_id=? AND execution_id=? AND revision=?", id, execution, revision))
}
