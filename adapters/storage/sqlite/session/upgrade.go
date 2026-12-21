package session

import (
	"context"
	"encoding/json"
	"time"
)

func sessionPayloadDataVersion(data json.RawMessage) (int, bool) {
	var header struct {
		DataVersion int `json:"data_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return 0, false
	}
	return header.DataVersion, true
}

// NeedsSessionPayloadUpgrade reports whether any persisted session payload's
// data_version would be advanced by transform.
func (s *Store) NeedsSessionPayloadUpgrade(ctx context.Context, transform func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM sessions`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return false, err
		}
		before, okBefore := sessionPayloadDataVersion(data)
		upgraded, err := transform(data)
		if err != nil {
			return false, err
		}
		after, okAfter := sessionPayloadDataVersion(upgraded)
		if !okBefore || !okAfter || after != before {
			return true, nil
		}
	}
	return false, rows.Err()
}

// UpgradeSessionPayloads rewrites only session payloads whose data_version
// changes under transform, leaving already-current sessions and active tasks
// untouched.
func (s *Store) UpgradeSessionPayloads(ctx context.Context, transform func(json.RawMessage) (json.RawMessage, error)) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,data FROM sessions`)
	if err != nil {
		return 0, err
	}
	type payload struct {
		id   string
		data []byte
	}
	var snapshots []payload
	for rows.Next() {
		var p payload
		if err := rows.Scan(&p.id, &p.data); err != nil {
			rows.Close()
			return 0, err
		}
		snapshots = append(snapshots, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	updated := 0
	for _, p := range snapshots {
		before, okBefore := sessionPayloadDataVersion(p.data)
		upgraded, err := transform(p.data)
		if err != nil {
			return 0, err
		}
		after, okAfter := sessionPayloadDataVersion(upgraded)
		if okBefore && okAfter && after == before {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data=? WHERE id=?`, []byte(upgraded), p.id); err != nil {
			return 0, err
		}
		updated++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

// UpgradeExecutions is used only by the offline upgrader after backup and lock
// acquisition. History and accounting transformations share its transaction.
func (s *Store) UpgradeExecutions(ctx context.Context, transform func(json.RawMessage) (json.RawMessage, error)) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,data FROM sessions`)
	if err != nil {
		return 0, err
	}
	type payload struct {
		id   string
		data []byte
	}
	var snapshots []payload
	for rows.Next() {
		var p payload
		if err := rows.Scan(&p.id, &p.data); err != nil {
			rows.Close()
			return 0, err
		}
		snapshots = append(snapshots, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, p := range snapshots {
		data, err := transform(p.data)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data=? WHERE id=?`, []byte(data), p.id); err != nil {
			return 0, err
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT session_id,queue_id,execution_id FROM queued_turn_inputs`)
	if err != nil {
		return 0, err
	}
	type identity struct{ session, queue, execution string }
	var pending []identity
	for rows.Next() {
		var id identity
		if err := rows.Scan(&id.session, &id.queue, &id.execution); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range pending {
		if err := upsertTurnResultTx(ctx, tx, id.session, id.execution, "discarded", nil, time.Now()); err != nil {
			return 0, err
		}
		event, _ := json.Marshal(map[string]any{"Kind": "task_discarded", "SessionID": id.session, "QueueID": id.queue, "ExecutionID": id.execution, "Status": "discarded"})
		if _, err := appendRuntimeEventTx(ctx, tx, id.session, event, time.Now()); err != nil {
			return 0, err
		}
	}
	for _, table := range []string{"queued_turn_inputs", "tool_invocations", "graph_resume_inputs", "execution_token_reservations", "execution_token_budgets"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(pending), nil
}
