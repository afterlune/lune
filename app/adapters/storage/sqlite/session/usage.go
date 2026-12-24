package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) CommitUsage(ctx context.Context, id, workspace string, w storage.UsageWrite) error {
	k := w.Key
	if k.RequestID == "" || w.Build == nil {
		return errors.New("usage request identity and projection are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var duplicate bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_log WHERE session_id=? AND execution_id=? AND agent_id=? AND request_id=? AND attempt=?)`, id, k.ExecutionID, k.AgentID, k.RequestID, k.Attempt).Scan(&duplicate)
	if err != nil {
		return err
	}
	var change storage.UsageChange
	err = modifyFieldsTx(ctx, tx, id, workspace, usageFields, func(prev json.RawMessage) (json.RawMessage, error) {
		var err error
		change, err = w.Build(prev, duplicate)
		if err == nil && duplicate {
			return nil, errUsageReplay
		}
		return change.Projection, err
	})
	if errors.Is(err, errUsageReplay) {
		return nil
	}
	if err != nil {
		return err
	}
	if !json.Valid(change.Record) || !json.Valid(change.Event) {
		return errors.New("invalid usage record or event")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO usage_log(session_id,execution_id,agent_id,request_id,attempt,payload) VALUES(?,?,?,?,?,?)`, id, k.ExecutionID, k.AgentID, k.RequestID, k.Attempt, []byte(change.Record)); err != nil {
		return err
	}
	if _, err = appendRuntimeEventTx(ctx, tx, id, change.Event, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

var errUsageReplay = errors.New("usage already committed")

func (s *Store) ResetTaskUsage(ctx context.Context, id, workspace string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = modifyFieldsTx(ctx, tx, id, workspace, taskUsageFields, storage.ResetTaskUsage); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO usage_log(session_id) VALUES(?)`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func usageHistory(ctx context.Context, tx *sql.Tx, id string) ([]json.RawMessage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT payload FROM usage_log WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var log []json.RawMessage
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		log = append(log, raw)
	}
	return log, rows.Err()
}
