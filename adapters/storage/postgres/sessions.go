package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
)

var (
	settingsFields  = []string{"settings"}
	usageFields     = []string{"usage_requests", "agent_usage", "task_usage", "session_usage"}
	taskUsageFields = []string{"task_usage"}
	approvalFields  = []string{"approvals"}
	pathGrantFields = []string{"path_grants"}
)

func (s *Store) Create(ctx context.Context, snapshot storage.Snapshot) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if snapshot.ID == "" || snapshot.Workspace == "" {
		return errors.New("session id and workspace are required")
	}
	if !json.Valid(snapshot.Data) {
		return errors.New("session data must be valid JSON")
	}
	updatedAt := snapshot.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	title, archived := extractSessionMeta(snapshot.Data)
	_, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (id, workspace, updated_at, title, archived, data)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, snapshot.ID, snapshot.Workspace, updatedAt.UnixNano(), title, archived, []byte(snapshot.Data))
	if err != nil {
		return fmt.Errorf("create session %q: %w", snapshot.ID, err)
	}
	return nil
}

func (s *Store) ReplaceDataIfUnchanged(ctx context.Context, id, workspace string, expected, replacement json.RawMessage) (bool, error) {
	if s == nil || s.pool == nil {
		return false, errors.New("postgres session store is not open")
	}
	if id == "" || workspace == "" || !json.Valid(expected) || !json.Valid(replacement) {
		return false, errors.New("session id, workspace, and valid data are required")
	}
	title, archived := extractSessionMeta(replacement)
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET title = $1, archived = $2, data = $3
		WHERE id = $4 AND workspace = $5 AND data = $6
	`, title, archived, []byte(replacement), id, workspace, []byte(expected))
	if err != nil {
		return false, fmt.Errorf("replace session data for %q: %w", id, err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *Store) UpdateTitle(ctx context.Context, id, workspace, title string) error {
	return s.updateMetadata(ctx, id, workspace, "title", title)
}

func (s *Store) SetArchived(ctx context.Context, id, workspace string, archived bool) error {
	return s.updateMetadata(ctx, id, workspace, "archived", archived)
}

func (s *Store) updateMetadata(ctx context.Context, id, workspace, key string, value any) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if id == "" || workspace == "" {
		return errors.New("session id and workspace are required")
	}
	if key != "title" && key != "archived" {
		return fmt.Errorf("unsupported session metadata field %q", key)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode session %s: %w", key, err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin session metadata update: %w", err)
	}
	defer tx.Rollback(ctx)

	var raw []byte
	err = tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 AND workspace = $2 FOR UPDATE`, id, workspace).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	if err != nil {
		return fmt.Errorf("load session %q metadata: %w", id, err)
	}

	nextData, err := setJSONFields(raw, map[string]json.RawMessage{key: encoded})
	if err != nil {
		return fmt.Errorf("update session %s for %q: %w", key, id, err)
	}
	title, archived := extractSessionMeta(nextData)
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET data = $1, title = $2, archived = $3, updated_at = $4
		WHERE id = $5 AND workspace = $6
	`, nextData, title, archived, time.Now().UnixNano(), id, workspace); err != nil {
		return fmt.Errorf("update session %s for %q: %w", key, id, err)
	}
	return tx.Commit(ctx)
}

func (s *Store) Delete(ctx context.Context, id, workspace string) (bool, error) {
	if s == nil || s.pool == nil {
		return false, errors.New("postgres session store is not open")
	}
	if id == "" || workspace == "" {
		return false, errors.New("session id and workspace are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin session deletion: %w", err)
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `DELETE FROM sessions WHERE id = $1 AND workspace = $2`, id, workspace)
	if err != nil {
		return false, fmt.Errorf("delete session %q: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	deleteStmts := []struct {
		name string
		sql  string
	}{
		{"token reservations", `DELETE FROM execution_token_reservations WHERE execution_id IN (SELECT execution_id FROM execution_token_budgets WHERE session_id = $1)`},
		{"token budgets", `DELETE FROM execution_token_budgets WHERE session_id = $1`},
		{"queued turns", `DELETE FROM queued_turn_inputs WHERE session_id = $1`},
		{"runtime events", `DELETE FROM runtime_events WHERE session_id = $1`},
		{"turn results", `DELETE FROM turn_results WHERE session_id = $1`},
		{"turn submission records", `DELETE FROM turn_submission_dedup WHERE session_id = $1`},
		{"user question drafts", `DELETE FROM user_question_drafts WHERE session_id = $1`},
		{"session document receipts", `DELETE FROM session_document_receipts WHERE session_id = $1`},
		{"session documents", `DELETE FROM session_documents WHERE session_id = $1`},
		{"graph resume inputs", `DELETE FROM graph_resume_inputs WHERE session_id = $1`},
		{"goal usage", `DELETE FROM goal_usage WHERE goal_id IN (SELECT goal_id FROM session_goals WHERE session_id = $1)`},
		{"session goals", `DELETE FROM session_goals WHERE session_id = $1`},
		{"tool invocations", `DELETE FROM tool_invocations WHERE session_id = $1`},
		{"commands", `DELETE FROM commands WHERE session_id = $1`},
	}
	for _, stmt := range deleteStmts {
		if _, err := tx.Exec(ctx, stmt.sql, id); err != nil {
			return false, fmt.Errorf("delete %s for session %q: %w", stmt.name, id, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit session deletion: %w", err)
	}
	return true, nil
}

func (s *Store) UpdateHistory(ctx context.Context, id, workspace string, history json.RawMessage) error {
	return s.UpdateConversation(ctx, id, workspace, history, json.RawMessage("null"), "", nil)
}

func (s *Store) UpdateConversation(ctx context.Context, id, workspace string, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if id == "" || workspace == "" || !json.Valid(history) || len(modelContext) > 0 && !json.Valid(modelContext) || len(agentContext) > 0 && !json.Valid(agentContext) {
		return errors.New("session id, workspace, valid history, and valid model context are required")
	}
	if len(agentContext) == 0 {
		agentContext = json.RawMessage("null")
	}
	if len(modelContext) == 0 {
		modelContext = json.RawMessage("null")
	}
	encodedKey, err := json.Marshal(contextKey)
	if err != nil {
		return err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin conversation update: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, id); err != nil {
		return err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 AND workspace = $2 FOR UPDATE`, id, workspace).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	if err != nil {
		return fmt.Errorf("load conversation for session %q: %w", id, err)
	}
	nextData, err := setJSONFields(raw, map[string]json.RawMessage{
		"history":           history,
		"model_context":     modelContext,
		"model_context_key": encodedKey,
		"agent_context":     agentContext,
	})
	if err != nil {
		return fmt.Errorf("encode conversation for session %q: %w", id, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE sessions SET data = $1, updated_at = $2 WHERE id = $3 AND workspace = $4`,
		nextData, time.Now().UnixNano(), id, workspace); err != nil {
		return fmt.Errorf("persist conversation for session %q: %w", id, err)
	}
	return tx.Commit(ctx)
}

func (s *Store) Latest(ctx context.Context, workspace string) (*storage.Snapshot, error) {
	rows, err := s.querySessions(ctx, `
		SELECT id, workspace, updated_at, data
		FROM sessions
		WHERE workspace = $1 AND archived = FALSE
		ORDER BY updated_at DESC LIMIT 1
	`, workspace)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (s *Store) Get(ctx context.Context, id, workspace string) (*storage.Snapshot, error) {
	if id == "" || workspace == "" {
		return nil, errors.New("session id and workspace are required")
	}
	rows, err := s.querySessions(ctx, `
		SELECT id, workspace, updated_at, data
		FROM sessions
		WHERE id = $1 AND workspace = $2 LIMIT 1
	`, id, workspace)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: %q in workspace", storage.ErrNotFound, id)
	}
	return &rows[0], nil
}

func (s *Store) List(ctx context.Context, workspace string, limit int, includeArchived bool) ([]storage.Snapshot, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	return s.querySessions(ctx, `
		SELECT id, workspace, updated_at, data
		FROM sessions
		WHERE workspace = $1 AND ($2 OR archived = FALSE)
		ORDER BY updated_at DESC LIMIT $3
	`, workspace, includeArchived, limit)
}

func (s *Store) ListPage(ctx context.Context, workspace string, offset, limit int, includeArchived bool) ([]storage.Snapshot, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("postgres session store is not open")
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("workspace is required")
	}
	if offset < 0 {
		return nil, errors.New("session page offset cannot be negative")
	}
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}
	return s.querySessions(ctx, `
		SELECT id, workspace, updated_at, data
		FROM sessions
		WHERE workspace = $1 AND ($2 OR archived = FALSE)
		ORDER BY updated_at DESC, id DESC LIMIT $3 OFFSET $4
	`, workspace, includeArchived, limit, offset)
}

func (s *Store) ListIndex(ctx context.Context, workspace string, includeArchived bool) ([]storage.IndexEntry, error) {
	if s == nil || s.pool == nil || ctx == nil {
		return nil, errors.New("postgres session store and context are required")
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("workspace is required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, updated_at, title, archived
		FROM sessions
		WHERE workspace = $1 AND ($2 OR archived = FALSE)
		ORDER BY updated_at DESC, id DESC
	`, workspace, includeArchived)
	if err != nil {
		return nil, fmt.Errorf("query session index: %w", err)
	}
	defer rows.Close()

	var entries []storage.IndexEntry
	for rows.Next() {
		var entry storage.IndexEntry
		var updatedAt int64
		if err := rows.Scan(&entry.ID, &updatedAt, &entry.Title, &entry.Archived); err != nil {
			return nil, fmt.Errorf("read session index: %w", err)
		}
		entry.UpdatedAt = time.Unix(0, updatedAt)
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session index: %w", err)
	}
	return entries, nil
}

func (s *Store) ListIDsPage(ctx context.Context, workspace string, offset, limit int, includeArchived bool) ([]string, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("postgres session store is not open")
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("workspace is required")
	}
	if offset < 0 {
		return nil, errors.New("session page offset cannot be negative")
	}
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM sessions
		WHERE workspace = $1 AND ($2 OR archived = FALSE)
		ORDER BY updated_at DESC, id DESC LIMIT $3 OFFSET $4
	`, workspace, includeArchived, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("query session ids: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read session id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session ids: %w", err)
	}
	return ids, nil
}

func (s *Store) querySessions(ctx context.Context, statement string, args ...any) ([]storage.Snapshot, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("postgres session store is not open")
	}
	rows, err := s.pool.Query(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var snapshots []storage.Snapshot
	for rows.Next() {
		var snapshot storage.Snapshot
		var updatedAt int64
		var data []byte
		if err := rows.Scan(&snapshot.ID, &snapshot.Workspace, &updatedAt, &data); err != nil {
			return nil, fmt.Errorf("read session: %w", err)
		}
		snapshot.UpdatedAt = time.Unix(0, updatedAt)
		snapshot.Data = append(json.RawMessage(nil), data...)
		snapshots = append(snapshots, snapshot)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read sessions: %w", err)
	}
	return snapshots, nil
}

func (s *Store) UpdateSettings(ctx context.Context, id, workspace string, settings json.RawMessage) error {
	if !json.Valid(settings) {
		return errors.New("settings must be valid JSON")
	}
	return s.modifyFields(ctx, id, workspace, settingsFields, false, func(json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]json.RawMessage{"settings": settings})
	})
}

func (s *Store) ModifyUsage(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, usageFields, true, mutate)
}

func (s *Store) ResetTaskUsage(ctx context.Context, id, workspace string) error {
	return s.modifyFields(ctx, id, workspace, taskUsageFields, true, func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"task_usage":{}}`), nil
	})
}

func (s *Store) ModifyApprovals(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, approvalFields, false, mutate)
}

func (s *Store) ModifyPathGrants(ctx context.Context, id, workspace string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	return s.modifyFields(ctx, id, workspace, pathGrantFields, false, mutate)
}

func (s *Store) modifyFields(ctx context.Context, id, workspace string, fields []string, checkLease bool, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	if s == nil || s.pool == nil || ctx == nil || id == "" || workspace == "" || mutate == nil {
		return errors.New("store, context, session identity, and mutation are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if checkLease {
		if err := checkLeaseFenceTx(ctx, tx, id); err != nil {
			return err
		}
	}

	if err := modifyFieldsTx(ctx, tx, id, workspace, fields, mutate); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func modifyFieldsTx(ctx context.Context, tx pgx.Tx, id, workspace string, fields []string, mutate func(json.RawMessage) (json.RawMessage, error)) error {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 AND workspace = $2 FOR UPDATE`, id, workspace).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	if err != nil {
		return err
	}

	doc := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("decode session %q JSON: %w", id, err)
	}
	prev := make(map[string]json.RawMessage, len(fields))
	for _, field := range fields {
		if v, ok := doc[field]; ok && len(v) > 0 {
			prev[field] = v
		} else {
			prev[field] = json.RawMessage("null")
		}
	}
	previousJSON, err := json.Marshal(prev)
	if err != nil {
		return err
	}

	updatedJSON, err := mutate(previousJSON)
	if err != nil {
		return err
	}
	nextFields := make(map[string]json.RawMessage)
	if err := json.Unmarshal(updatedJSON, &nextFields); err != nil {
		return fmt.Errorf("decode mutated fields: %w", err)
	}
	patch := make(map[string]json.RawMessage, len(fields))
	for _, field := range fields {
		if v, ok := nextFields[field]; ok && len(v) > 0 {
			patch[field] = v
		} else {
			patch[field] = json.RawMessage("null")
		}
	}

	nextRaw, err := setJSONFields(raw, patch)
	if err != nil {
		return err
	}
	title, archived := extractSessionMeta(nextRaw)
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET data = $1, title = $2, archived = $3, updated_at = $4
		WHERE id = $5 AND workspace = $6
	`, nextRaw, title, archived, time.Now().UnixNano(), id, workspace); err != nil {
		return err
	}
	return nil
}

func setJSONFields(raw []byte, updates map[string]json.RawMessage) ([]byte, error) {
	doc := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	for k, v := range updates {
		if len(v) == 0 {
			doc[k] = json.RawMessage("null")
		} else {
			doc[k] = append(json.RawMessage(nil), v...)
		}
	}
	return json.Marshal(doc)
}
