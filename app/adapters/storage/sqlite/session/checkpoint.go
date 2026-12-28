package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) LoadCheckpoint(ctx context.Context, id string) (storage.Checkpoint, error) {
	cp := storage.Checkpoint{RunID: id}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return cp, err
	}
	defer tx.Rollback()
	cp, err = readCheckpoint(ctx, tx, id)
	if err == nil {
		err = transformCheckpoint(ctx, tx, &cp, false)
	}
	return cp, err
}

func (s *Store) LoadCheckpointHeader(ctx context.Context, id string) (storage.CheckpointHeader, error) {
	cp, err := readCheckpoint(ctx, s.db, id)
	return storage.CheckpointHeader(cp), err
}

func readCheckpoint(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (storage.Checkpoint, error) {
	cp := storage.Checkpoint{RunID: id}
	err := db.QueryRowContext(ctx, "SELECT execution_id,revision,payload FROM execution_checkpoints WHERE run_id=?", id).Scan(&cp.ExecutionID, &cp.Revision, &cp.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return cp, storage.ErrCheckpointNotFound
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
	return s.saveCheckpoint(ctx, cp, consume, nil, nil)
}

func (s *Store) SaveToolReplyCheckpoint(ctx context.Context, cp storage.Checkpoint, d *storage.ConversationDelta, consume storage.ResumeInput, finish storage.ToolReply) error {
	if !finish.Valid() {
		return storage.ErrCheckpointConflict
	}
	return s.saveCheckpoint(ctx, cp, &consume, d, &finish)
}

func (s *Store) saveCheckpoint(ctx context.Context, cp storage.Checkpoint, consume *storage.ResumeInput, d *storage.ConversationDelta, finish *storage.ToolReply) error {
	if d != nil {
		if err := validateDelta(cp, *d, consume); err != nil {
			return err
		}
	}
	if cp.RunID == "" || cp.ExecutionID == "" || cp.Revision == 0 || cp.Revision == 1 && cp.PreviousExecutionID != "" {
		return storage.ErrCheckpointConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if d == nil {
		if err = transformCheckpoint(ctx, tx, &cp, true); err != nil {
			return err
		}
	}
	if cp.Revision == 1 {
		err = insertPackedCheckpoint(ctx, tx, cp)
	} else {
		err = checkChanged(tx.ExecContext(ctx, "UPDATE execution_checkpoints SET execution_id=?,revision=?,payload=? WHERE run_id=? AND execution_id=? AND revision=?", cp.ExecutionID, cp.Revision, []byte(cp.Payload), cp.RunID, cp.ExpectedExecutionID(), cp.Revision-1))
	}
	if err != nil {
		return err
	}
	if d != nil {
		if err = storeDelta(ctx, tx, cp, *d); err != nil {
			return err
		}
	}
	if consume != nil {
		if consume.RunID != cp.RunID {
			return storage.ErrCheckpointConflict
		}
		err = checkChanged(tx.ExecContext(ctx, "UPDATE resume_inputs SET consumed=1,payload=X'' WHERE session_id=? AND run_id=? AND invocation_id=? AND call_id=? AND consumed=0 AND payload=?", consume.SessionID, cp.RunID, consume.InvocationID, consume.CallID, consume.Payload))
		if err != nil {
			return err
		}
		if finish != nil {
			now := time.Now()
			if err = checkChanged(tx.ExecContext(ctx, `UPDATE tool_invocations SET status=?,output=?,updated_at=?
 WHERE session_id=? AND run_id=? AND execution_id=? AND invocation_id=? AND output=? AND status=?`,
				storage.ToolInvocationCompleted, []byte(finish.Output), now.UnixNano(), consume.SessionID, cp.RunID, cp.ExecutionID, finish.InvocationID, []byte(finish.Previous), storage.ToolInvocationWaiting)); err != nil {
				return err
			}
			if _, err = appendRuntimeEventTx(ctx, tx, consume.SessionID, finish.Event, now); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = checkChanged(tx.ExecContext(ctx, "DELETE FROM execution_checkpoints WHERE run_id=? AND execution_id=? AND revision=?", id, execution, revision)); err != nil {
		return err
	}
	if err = checkpointHistory(id).remove(ctx, tx); err != nil {
		return err
	}
	// A fork inherits the original wait owner. The guarded delete above owns the entire run inbox.
	if _, err = tx.ExecContext(ctx, "DELETE FROM resume_inputs WHERE run_id=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

func checkLiveCheckpoint(ctx context.Context, tx *sql.Tx, ref storage.CheckpointRef) error {
	var live bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM execution_checkpoints WHERE run_id=? AND execution_id=? AND revision=?)
 AND NOT EXISTS(SELECT 1 FROM turn_results WHERE session_id=? AND execution_id=? AND status<>'paused')`, ref.RunID, ref.ExecutionID, ref.Revision, ref.SessionID, ref.ExecutionID).Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return storage.ErrCheckpointConflict
	}
	return nil
}

func insertCheckpoint(ctx context.Context, tx *sql.Tx, cp storage.Checkpoint) error {
	if err := transformCheckpoint(ctx, tx, &cp, true); err != nil {
		return err
	}
	return insertPackedCheckpoint(ctx, tx, cp)
}

func insertPackedCheckpoint(ctx context.Context, tx *sql.Tx, cp storage.Checkpoint) error {
	return checkChanged(tx.ExecContext(ctx, "INSERT INTO execution_checkpoints(run_id,execution_id,revision,payload) VALUES(?,?,1,?) ON CONFLICT DO NOTHING", cp.RunID, cp.ExecutionID, []byte(cp.Payload)))
}

func (s *Store) ExecutionCheckpoint(ctx context.Context, id string) (storage.Checkpoint, storage.HistoryPrefix, error) {
	var prefix storage.ConversationPrefix
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return storage.Checkpoint{}, prefix.Transcript, err
	}
	defer tx.Rollback()
	cp, err := readCheckpoint(ctx, tx, id)
	if err != nil {
		return cp, prefix.Transcript, err
	}
	var envelope struct{ State json.RawMessage }
	if err = json.Unmarshal(cp.Payload, &envelope); err != nil {
		return cp, prefix.Transcript, err
	}
	state, err := checkpointHistory(id).execution(ctx, tx, envelope.State, &prefix)
	if err != nil {
		return cp, prefix.Transcript, err
	}
	cp.Payload, err = replaceFields(cp.Payload, map[string]json.RawMessage{"State": state})
	return cp, prefix.Transcript, err
}
