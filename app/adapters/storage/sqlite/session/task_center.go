package session

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"
)

// TaskSummary deliberately excludes prompts, tool arguments, replies and
// approval payloads. Controls require a new, live view of the exact session.
type TaskSummary struct {
	Workspace, SessionID, ExecutionID, Title, Status, Model, Tool, Waiting string
	Started, Updated                                                       time.Time
	Tokens                                                                 int64
	Measured, Occupied                                                     bool
}

func ReadTasks(ctx context.Context, path, workspace string) ([]TaskSummary, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Resolve session metadata and live tools once per task before expanding
	// usage attempts. A long turn can have hundreds of usage records.
	rows, err := db.QueryContext(ctx, `WITH recent AS (
 SELECT session_id,execution_id,status,updated_at FROM turn_results
 WHERE status IN ('completed','failed','cancelled','discarded') ORDER BY updated_at DESC LIMIT 100
 ), tasks AS (
 SELECT session_id,execution_id,status,updated_at FROM queued_turn_inputs
 UNION ALL SELECT * FROM recent
 ), summaries AS MATERIALIZED (
 SELECT t.session_id,t.execution_id,t.status,t.updated_at,
 COALESCE(json_extract(CAST(s.data AS TEXT),'$.title'),'') AS title,
 COALESCE((SELECT min(created_at) FROM execution_log WHERE session_id=t.session_id AND execution_id=t.execution_id AND status='active'),0) AS started,
 COALESCE((SELECT name FROM tool_invocations WHERE session_id=t.session_id AND execution_id=t.execution_id AND status IN ('running','waiting','unknown') ORDER BY updated_at DESC LIMIT 1),'') AS tool
 FROM tasks t JOIN sessions s ON s.id=t.session_id
 WHERE s.workspace=? AND json_type(CAST(s.data AS TEXT),'$.delegation') IS NULL
 )
 SELECT t.*,coalesce(json_extract(CAST(u.payload AS TEXT),'$.model'),''),
 coalesce(json_extract(CAST(u.payload AS TEXT),'$.available'),0),
 coalesce(json_extract(CAST(u.payload AS TEXT),'$.usage.total_tokens'),0)
 FROM summaries t LEFT JOIN usage_log u ON u.session_id=t.session_id AND u.execution_id=t.execution_id
 AND json_valid(CAST(u.payload AS TEXT))
 ORDER BY t.updated_at DESC,t.session_id,t.execution_id,u.seq`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskSummary
	for rows.Next() {
		var t TaskSummary
		var updated, start, tokens int64
		var model string
		var measured bool

		if err := rows.Scan(&t.SessionID, &t.ExecutionID, &t.Status, &updated, &t.Title, &start, &t.Tool, &model, &measured, &tokens); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].SessionID != t.SessionID || out[len(out)-1].ExecutionID != t.ExecutionID {
			t.Workspace = workspace
			t.Updated = time.Unix(0, updated)
			if start > 0 {
				t.Started = time.Unix(0, start)
			}
			if t.Status == "active" {
				t.Status = "running"
			}
			out = append(out, t)
		}
		row := &out[len(out)-1]
		if model != "" {
			row.Model = model
		}
		if measured {
			row.Measured = true
			row.Tokens += tokens
		}
	}
	return out, rows.Err()
}

// ReadTaskReceipt reconciles a local scheduler claim without opening a
// runtime or mistaking a later turn in the same session for this request.
func ReadTaskReceipt(ctx context.Context, path, workspace, id, submission string) (string, string, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return "", "", err
	}
	defer db.Close()
	var exec, status string
	err = db.QueryRowContext(ctx, `SELECT json_extract(CAST(d.result AS TEXT),'$.executionId'),coalesce(t.status,'accepted')
 FROM turn_submission_dedup d JOIN sessions s ON s.id=d.session_id
 LEFT JOIN turn_results t ON t.session_id=s.id AND t.execution_id=json_extract(CAST(d.result AS TEXT),'$.executionId')
 WHERE s.workspace=? AND s.id=? AND d.submission_id=?`, workspace, id, submission).Scan(&exec, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return exec, status, err
}
