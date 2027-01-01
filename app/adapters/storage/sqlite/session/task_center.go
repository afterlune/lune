package session

import (
	"context"
	"encoding/json"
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
	// Include the entire live queue independently of the recent history limit.
	rows, err := db.QueryContext(ctx, `WITH recent AS (
 SELECT session_id,execution_id,status,updated_at FROM turn_results
 WHERE status IN ('completed','failed','cancelled','discarded') ORDER BY updated_at DESC LIMIT 100
 ), tasks AS (
 SELECT session_id,execution_id,status,updated_at FROM queued_turn_inputs
 UNION ALL SELECT * FROM recent
 )
 SELECT t.session_id,t.execution_id,t.status,t.updated_at,
 COALESCE(json_extract(CAST(s.data AS TEXT),'$.title'),''),
 COALESCE((SELECT min(created_at) FROM execution_log WHERE session_id=t.session_id AND execution_id=t.execution_id AND status='active'),0),
 COALESCE((SELECT name FROM tool_invocations WHERE session_id=t.session_id AND execution_id=t.execution_id AND status IN ('running','waiting','unknown') ORDER BY updated_at DESC LIMIT 1),''),
 u.payload
 FROM tasks t JOIN sessions s ON s.id=t.session_id
 LEFT JOIN usage_log u ON u.session_id=t.session_id AND u.execution_id=t.execution_id
 WHERE s.workspace=? ORDER BY t.updated_at DESC,t.session_id,t.execution_id,u.seq`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskSummary
	for rows.Next() {
		var t TaskSummary
		var updated, start int64
		var usage []byte
		if err := rows.Scan(&t.SessionID, &t.ExecutionID, &t.Status, &updated, &t.Title, &start, &t.Tool, &usage); err != nil {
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
		if len(usage) == 0 {
			continue
		}
		var record struct {
			Model     string
			Available bool
			Usage     struct {
				Total int64 `json:"total_tokens"`
			}
		}
		if json.Unmarshal(usage, &record) != nil {
			continue
		}
		row := &out[len(out)-1]
		if record.Model != "" {
			row.Model = record.Model
		}
		if record.Available {
			row.Measured = true
			row.Tokens += record.Usage.Total
		}
	}
	return out, rows.Err()
}
