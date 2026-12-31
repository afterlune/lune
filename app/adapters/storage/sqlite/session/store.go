package session

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

var ErrNotFound = storage.ErrNotFound

const updateConversationSQL = `UPDATE sessions SET data = CAST(json_set(CAST(data AS TEXT),
    '$.` + storage.FieldHistory + `', json(?),
    '$.` + storage.FieldOrigins + `', json(?),
    '$.` + storage.FieldModelContext + `', json(?),
    '$.` + storage.FieldModelContextKey + `', ?,
    '$.` + storage.FieldAgentContext + `', json(?)) AS BLOB),
 updated_at=? WHERE id=?`

const visibleSessionSQL = `json_type(CAST(data AS TEXT), '$.` + storage.FieldDelegation + `') IS NULL AND (? OR coalesce(json_extract(CAST(data AS TEXT), '$.` + storage.FieldArchived + `'), 0) = 0)`
const indexColumnsSQL = `COALESCE(json_extract(CAST(data AS TEXT), '$.` + storage.FieldTitle + `'), ''),
			COALESCE(json_extract(CAST(data AS TEXT), '$.` + storage.FieldArchived + `'), 0),
			COALESCE(json_extract(CAST(data AS TEXT), '$.` + storage.FieldWorkspaceIdentity + `'), '')`

type Snapshot = storage.Snapshot

type IndexEntry = storage.IndexEntry

var _ storage.SessionStore = (*Store)(nil)

type Store struct {
	db *sql.DB
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Create(ctx context.Context, snapshot Snapshot) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = insertSession(ctx, tx, snapshot); err != nil {
		return err
	}
	return tx.Commit()
}

func insertSession(ctx context.Context, db *sql.Tx, snapshot Snapshot) error {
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
	data, err := sessionHistory(snapshot.ID).pack(ctx, db, snapshot.Data)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO sessions(id,workspace,updated_at,data) VALUES(?,?,?,?)`, snapshot.ID, snapshot.Workspace, updatedAt.UnixNano(), data)
	if err != nil {
		return fmt.Errorf("create session %q: %w", snapshot.ID, err)
	}
	return nil
}

// ReplaceDataIfUnchanged replaces a payload only when it still matches the
// version read by the caller. It leaves updated_at untouched so schema
// migrations do not reorder sessions.
func (s *Store) ReplaceDataIfUnchanged(ctx context.Context, id, workspace string, expected, replacement json.RawMessage) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("session store is not open")
	}
	if id == "" || workspace == "" || !json.Valid(expected) || !json.Valid(replacement) {
		return false, errors.New("session id, workspace, and valid data are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current []byte
	err = tx.QueryRowContext(ctx, "SELECT data FROM sessions WHERE id=? AND workspace=?", id, workspace).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	o := sessionHistory(id)
	full, err := o.unpack(ctx, tx, current)
	if err != nil || !bytes.Equal(full, expected) {
		return false, err
	}
	packed, err := o.pack(ctx, tx, replacement)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sessions SET data=? WHERE id=? AND workspace=?", packed, id, workspace); err != nil {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func (s *Store) UpdateTitle(ctx context.Context, id, workspace, title string) error {
	return s.updateMetadata(ctx, id, workspace, storage.FieldTitle, title)
}

func (s *Store) SetArchived(ctx context.Context, id, workspace string, archived bool) error {
	return s.updateMetadata(ctx, id, workspace, storage.FieldArchived, archived)
}

func (s *Store) updateMetadata(ctx context.Context, id, workspace, key string, value any) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
	}
	if id == "" || workspace == "" {
		return errors.New("session id and workspace are required")
	}
	if key != storage.FieldTitle && key != storage.FieldArchived {
		return fmt.Errorf("unsupported session metadata field %q", key)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode session %s: %w", key, err)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		SET data = CAST(json_set(CAST(data AS TEXT), ?, json(?)) AS BLOB), updated_at = ?
		WHERE id = ? AND workspace = ?
	`, "$."+key, string(encoded), time.Now().UnixNano(), id, workspace)
	if err != nil {
		return fmt.Errorf("update session %s for %q: %w", key, id, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check session metadata update: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	return nil
}

func (s *Store) Delete(ctx context.Context, workspace string, targets ...storage.SessionDeletion) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("session store is not open")
	}
	if workspace == "" || len(targets) == 0 {
		return false, errors.New("workspace and deletion targets are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if seen[target.ID] {
			return false, storage.ErrCheckpointConflict
		}
		seen[target.ID] = true
		id := target.ID
		run := storage.SessionRunID(id)
		var delegation, children []byte
		var execution string
		var revision uint64
		err := tx.QueryRowContext(ctx, `SELECT json_extract(CAST(s.data AS TEXT),'$.`+storage.FieldDelegation+`'), d.data,
			coalesce(cp.execution_id,''),coalesce(cp.revision,0)
			FROM sessions s
			LEFT JOIN session_documents d ON d.session_id=s.id AND d.namespace=? AND d.doc_key=?
			LEFT JOIN execution_checkpoints cp ON cp.run_id=? WHERE s.id=? AND s.workspace=?`,
			storage.ChildrenNamespace, storage.ActiveChildren, run, id, workspace).Scan(&delegation, &children, &execution, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !target.Matches(delegation, children, execution, revision) {
			return false, storage.ErrCheckpointConflict
		}
		if err := deleteSession(ctx, tx, id, workspace, run); err != nil {
			return false, fmt.Errorf("delete session %q: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func deleteSession(ctx context.Context, tx *sql.Tx, id, workspace, run string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM execution_checkpoints WHERE run_id=?`, run); err != nil {
		return err
	}
	if err := checkpointHistory(run).remove(ctx, tx); err != nil {
		return err
	}
	if err := sessionHistory(id).remove(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_changes WHERE session_id=?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tool_invocations WHERE session_id=?", id); err != nil {
		return fmt.Errorf("delete session invocations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM resume_inputs WHERE session_id=?", id); err != nil {
		return fmt.Errorf("delete session replies: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM execution_token_reservations WHERE execution_id IN
		(SELECT execution_id FROM execution_token_budgets WHERE session_id = ?)`, id); err != nil {
		return fmt.Errorf("delete token reservations for session %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM execution_token_budgets WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("delete token budgets for session %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM queued_turn_inputs WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("delete queued turns for session %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_log WHERE session_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM execution_log WHERE session_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runtime_events WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("delete runtime events for session %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_results WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("delete turn results for session %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM turn_submission_dedup WHERE session_id = ?`, id); err != nil {
		return fmt.Errorf("delete turn submission records: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_document_receipts WHERE session_id=?`, id); err != nil {
		return fmt.Errorf("delete session document receipts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_documents WHERE session_id=?`, id); err != nil {
		return fmt.Errorf("delete session documents: %w", err)
	}
	return checkChanged(tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=? AND workspace=?`, id, workspace))
}

// UpdateHistory replaces the canonical conversation and discards any cached
// provider context because it no longer corresponds to that transcript.
func (s *Store) UpdateHistory(ctx context.Context, id, workspace string, history json.RawMessage) error {
	return s.UpdateConversation(ctx, id, workspace, history, json.RawMessage("null"), "", nil)
}

// UpdateConversation atomically replaces the canonical transcript and its
// active provider context. A single SQL update keeps them consistent with the
// execution checkpoint lifecycle.
func (s *Store) UpdateConversation(ctx context.Context, id, workspace string, history, modelContext json.RawMessage, contextKey string, agentContext json.RawMessage) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var saved []byte
	if err := tx.QueryRowContext(ctx, "SELECT data FROM sessions WHERE id=? AND workspace=?", id, workspace).Scan(&saved); err != nil {
		return err
	}
	saved, err = sessionHistory(id).unpack(ctx, tx, saved)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(saved, &fields); err != nil {
		return err
	}
	origins, err := storage.RetainedOrigins(fields[storage.FieldOrigins], fields[storage.FieldHistory], history)
	if err != nil {
		return err
	}
	history, origins, modelContext, err = packConversation(ctx, tx, id, history, origins, modelContext)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, updateConversationSQL+` AND workspace=?`, string(history), string(origins), string(modelContext), contextKey, string(agentContext), time.Now().UnixNano(), id, workspace)
	if err != nil {
		return fmt.Errorf("persist conversation for session %q: %w", id, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check session conversation update: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("session %q does not exist in workspace", id)
	}
	return tx.Commit()
}

func (s *Store) Latest(ctx context.Context, workspace string) (*Snapshot, error) {
	rows, err := s.query(ctx, `
		SELECT id, workspace, updated_at, data FROM sessions
		WHERE workspace = ? AND `+visibleSessionSQL+`
		ORDER BY updated_at DESC LIMIT 1
	`, workspace, false)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (s *Store) Get(ctx context.Context, id, workspace string) (*Snapshot, error) {
	return s.get(ctx, id, workspace, false)
}
func (s *Store) ExecutionSession(ctx context.Context, id, workspace string) (*Snapshot, error) {
	return s.get(ctx, id, workspace, true)
}
func (s *Store) get(ctx context.Context, id, workspace string, execution bool) (*Snapshot, error) {
	if id == "" || workspace == "" {
		return nil, errors.New("session id and workspace are required")
	}
	rows, err := s.querySessions(ctx, execution, `
		SELECT id, workspace, updated_at, data FROM sessions
		WHERE id = ? AND workspace = ? LIMIT 1
	`, id, workspace)
	if err != nil || len(rows) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %q in workspace", ErrNotFound, id)
	}
	return &rows[0], nil
}

func (s *Store) List(ctx context.Context, workspace string, limit int, includeArchived bool) ([]Snapshot, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	return s.query(ctx, `
		SELECT id, workspace, updated_at, data FROM sessions
		WHERE workspace = ? AND `+visibleSessionSQL+`
		ORDER BY updated_at DESC LIMIT ?
	`, workspace, includeArchived, limit)
}

// ListPage returns a stable page of sessions ordered from newest to oldest.
func (s *Store) ListPage(ctx context.Context, workspace string, offset, limit int, includeArchived bool) ([]Snapshot, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("session store is not open")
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
	return s.query(ctx, `
		SELECT id, workspace, updated_at, data FROM sessions
		WHERE workspace = ? AND `+visibleSessionSQL+`
		ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?
	`, workspace, includeArchived, limit, offset)
}

// ListIndex returns all session metadata from one SQLite statement snapshot.
func (s *Store) ListIndex(ctx context.Context, workspace string, includeArchived bool) ([]IndexEntry, error) {
	if s == nil || s.db == nil || ctx == nil {
		return nil, errors.New("session store and context are required")
	}
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("workspace is required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, updated_at,
			`+indexColumnsSQL+`
		FROM sessions
		WHERE workspace = ? AND `+visibleSessionSQL+`
		ORDER BY updated_at DESC, id DESC
	`, workspace, includeArchived)
	if err != nil {
		return nil, fmt.Errorf("query session index: %w", err)
	}
	defer rows.Close()

	var entries []IndexEntry
	for rows.Next() {
		var entry IndexEntry
		var updatedAt int64
		var archived int64
		if err := rows.Scan(&entry.ID, &updatedAt, &entry.Title, &archived, &entry.WorkspaceIdentity); err != nil {
			return nil, fmt.Errorf("read session index: %w", err)
		}
		entry.UpdatedAt = time.Unix(0, updatedAt)
		entry.Archived = archived != 0
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session index: %w", err)
	}
	return entries, nil
}

// WorkspaceIndexEntry contains session metadata along with its owning workspace.
type WorkspaceIndexEntry struct {
	ID                string
	Workspace         string
	WorkspaceIdentity string
	UpdatedAt         time.Time
	Title             string
	Archived          bool
}

// ListAllIndex returns session metadata across all workspaces stored in this
// SQLite database.
func (s *Store) ListAllIndex(ctx context.Context, includeArchived bool) ([]WorkspaceIndexEntry, error) {
	if s == nil || s.db == nil || ctx == nil {
		return nil, errors.New("session store and context are required")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, workspace, updated_at,
			`+indexColumnsSQL+`
		FROM sessions
		WHERE `+visibleSessionSQL+`
		ORDER BY updated_at DESC, id DESC
	`, includeArchived)
	if err != nil {
		return nil, fmt.Errorf("query all session index: %w", err)
	}
	defer rows.Close()

	var entries []WorkspaceIndexEntry
	for rows.Next() {
		var entry WorkspaceIndexEntry
		var updatedAt int64
		var archived int64
		if err := rows.Scan(&entry.ID, &entry.Workspace, &updatedAt, &entry.Title, &archived, &entry.WorkspaceIdentity); err != nil {
			return nil, fmt.Errorf("read all session index: %w", err)
		}
		entry.UpdatedAt = time.Unix(0, updatedAt)
		entry.Archived = archived != 0
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read all session index: %w", err)
	}
	return entries, nil
}

// ListIDsPage returns session IDs without reading the serialized transcript.
// It keeps task dashboards efficient for sessions with large histories.
// TaskHeaders snapshots all visible sessions, including archived ones, in
// one query. Keep large message pages and queue requests out of this path.
func (s *Store) TaskHeaders(ctx context.Context, workspace string) ([]storage.TaskHeader, error) {
	rows, err := s.db.QueryContext(ctx, `
    SELECT s.id,coalesce(c.execution_id,''),coalesce(json_extract(CAST(c.payload AS TEXT),'$.Completed'),0),
        coalesce(q.queue_id,''),coalesce(q.execution_id,''),coalesce(q.status,''), CASE WHEN q.status='paused' THEN json_object('retry_at', json_extract(CAST(q.request AS TEXT),'$.retry_at')) END
    FROM sessions s
    LEFT JOIN execution_checkpoints c ON c.run_id=CASE WHEN s.id=? THEN s.id ELSE ?||s.id END
        AND NOT EXISTS (SELECT 1 FROM turn_results r WHERE r.session_id=s.id AND r.execution_id=c.execution_id AND r.status<>'paused')
    LEFT JOIN queued_turn_inputs q ON q.session_id=s.id
    WHERE s.workspace=? AND json_type(CAST(s.data AS TEXT),'$.`+storage.FieldDelegation+`') IS NULL
    ORDER BY s.updated_at DESC,s.id DESC,q.position`, storage.ActiveRunID, storage.SessionRunPrefix, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.TaskHeader
	for rows.Next() {
		var h storage.TaskHeader
		var q storage.QueuedTurn
		var request []byte
		if err = rows.Scan(&h.SessionID, &h.CheckpointExecution, &h.Completed, &q.QueueID, &q.ExecutionID, &q.Status, &request); err != nil {
			return nil, err
		}
		q.Request = request
		if len(out) == 0 || out[len(out)-1].SessionID != h.SessionID {
			out = append(out, h)
		}
		if q.QueueID != "" {
			q.SessionID = h.SessionID
			last := &out[len(out)-1]
			last.Queue = append(last.Queue, q)
		}
	}
	return out, rows.Err()
}

func (s *Store) query(ctx context.Context, statement string, args ...any) ([]Snapshot, error) {
	return s.querySessions(ctx, false, statement, args...)
}
func (s *Store) querySessions(ctx context.Context, execution bool, statement string, args ...any) ([]Snapshot, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("session store is not open")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var snapshots []Snapshot
	for rows.Next() {
		var snapshot Snapshot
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
	for i := range snapshots {
		v := &snapshots[i]
		o := sessionHistory(v.ID)
		if execution {
			v.Data, err = o.execution(ctx, tx, v.Data, &v.Prefix)
		} else {
			v.Data, err = o.expand(ctx, tx, v.Data, &v.Prefix)
		}
		if err != nil {
			return nil, err
		}
	}
	return snapshots, nil
}
