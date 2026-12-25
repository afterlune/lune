package session

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) RecoverySnapshot(ctx context.Context, id string) (storage.RecoverySnapshot, error) {
	var out storage.RecoverySnapshot
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if out.Queue, err = readQueue(ctx, tx, id); err != nil {
		return out, err
	}
	if out.Records, err = executionRecords(ctx, tx, id); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT execution_id,status FROM turn_results WHERE session_id=? AND status<>'paused'", id)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Terminal = make(map[string]string)
	for rows.Next() {
		var execution, status string
		if err := rows.Scan(&execution, &status); err != nil {
			return out, err
		}
		out.Terminal[execution] = status
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if out.Usage, err = usageHistory(ctx, tx, id); err != nil {
		return out, err
	}
	var projection []byte
	err = tx.QueryRowContext(ctx, fieldProjection(storage.UsageFields()...)+" WHERE id=?", id).Scan(&projection)
	if errors.Is(err, sql.ErrNoRows) {
		return out, storage.ErrNotFound
	}
	out.Projection = projection
	return out, err
}
func executionRecords(ctx context.Context, tx *sql.Tx, id string) ([]storage.ExecutionRecord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,execution_id,status,created_at FROM execution_log WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []storage.ExecutionRecord
	for rows.Next() {
		var r storage.ExecutionRecord
		var at int64
		if err := rows.Scan(&r.Sequence, &r.ExecutionID, &r.Status, &at); err != nil {
			return nil, err
		}
		r.At = time.Unix(0, at)
		records = append(records, r)
	}
	return records, rows.Err()
}
