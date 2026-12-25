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

func usageHistory(ctx context.Context, tx *sql.Tx, id string) ([]json.RawMessage, []storage.UsageKey, error) {
	rows, err := tx.QueryContext(ctx, `SELECT payload,execution_id,agent_id,request_id,attempt FROM usage_log WHERE session_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var log []json.RawMessage
	var keys []storage.UsageKey
	for rows.Next() {
		var raw []byte
		var exec, agent, request sql.NullString
		var attempt sql.NullInt64
		if err := rows.Scan(&raw, &exec, &agent, &request, &attempt); err != nil {
			return nil, nil, err
		}
		if (raw != nil) != (exec.Valid && agent.Valid && request.Valid && attempt.Valid) || raw == nil && (exec.Valid || agent.Valid || request.Valid || attempt.Valid) {
			return nil, nil, errors.New("invalid usage journal key")
		}
		keys = append(keys, storage.UsageKey{ExecutionID: exec.String, AgentID: agent.String, RequestID: request.String, Attempt: int(attempt.Int64)})
		log = append(log, raw)
	}
	return log, keys, rows.Err()
}

func (s *Store) RepairUsage(ctx context.Context, id string, build storage.UsageRebuilder) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	snapshot, err := recoverySnapshotTx(ctx, tx, id)
	if err != nil {
		return err
	}
	projection, err := build(snapshot)
	if err != nil || projection == nil {
		return err
	}
	if err = modifyFieldsTx(ctx, tx, id, snapshot.Workspace, usageFields, func(json.RawMessage) (json.RawMessage, error) { return projection, nil }); err != nil {
		return err
	}
	return tx.Commit()
}
