package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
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
	return recoverySnapshotTx(ctx, tx, id)
}

func recoverySnapshotTx(ctx context.Context, tx *sql.Tx, id string) (storage.RecoverySnapshot, error) {
	var out storage.RecoverySnapshot
	if err := tx.QueryRowContext(ctx, "SELECT workspace,coalesce(json_extract(data,'$.data_version'),0) FROM sessions WHERE id=?", id).Scan(&out.Workspace, &out.DataVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = storage.ErrNotFound
		}
		return out, err
	}
	var err error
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
	if out.Usage, out.UsageKeys, err = usageHistory(ctx, tx, id); err != nil {
		return out, err
	}
	var nr, nu int
	err = tx.QueryRowContext(ctx, "SELECT executions,usage FROM journal_counts WHERE session_id=?", id).Scan(&nr, &nu)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if nr != len(out.Records) || nu != len(out.Usage) {
		return out, errors.New("incomplete execution or usage journal")
	}
	counts, err := tx.QueryContext(ctx, "SELECT b.execution_id,count(r.id),count(r.actual_tokens),coalesce(sum(r.actual_tokens),0) FROM execution_token_budgets b LEFT JOIN execution_token_reservations r ON b.execution_id=r.execution_id WHERE b.session_id=? GROUP BY b.execution_id", id)
	if err != nil {
		return out, err
	}
	defer counts.Close()
	out.Reservations = map[string]storage.ReservationCounts{}
	for counts.Next() {
		var exec string
		var n storage.ReservationCounts
		if err := counts.Scan(&exec, &n.Reserved, &n.Settled, &n.Tokens); err != nil {
			return out, err
		}
		out.Reservations[exec] = n
	}
	if err := counts.Err(); err != nil {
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

// Inspect opens an existing database without schema initialization. Repair is
// serialized with live owners and rechecks evidence within the write transaction.
func Inspect(ctx context.Context, path, workspace, id string, review storage.UsageRebuilder, repair bool) error {
	params := url.Values{"mode": {"ro"}}
	if repair {
		if _, err := os.Stat(path); err != nil {
			return err
		}
		lock, err := AcquireSessionLock(filepath.Dir(path), id)
		if err != nil {
			return err
		}
		defer lock.Close()
		params = url.Values{"mode": {"rw"}, "_txlock": {"immediate"}}
	}
	db, err := openDatabase(path, params)
	if err != nil {
		return err
	}
	defer db.Close()
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version != currentSchemaVersion {
		return errors.New("unsupported database schema")
	}
	check := func(snapshot storage.RecoverySnapshot) (json.RawMessage, error) {
		if snapshot.Workspace != workspace {
			return nil, storage.ErrNotFound
		}
		return review(snapshot)
	}
	s := &Store{db: db}
	if repair {
		return s.RepairUsage(ctx, id, check)
	}
	snapshot, err := s.RecoverySnapshot(ctx, id)
	if err != nil {
		return err
	}
	_, err = check(snapshot)
	return err
}
