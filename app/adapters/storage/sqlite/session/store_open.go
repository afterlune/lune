package session

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 23

func openReadOnly(path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve session database path: %w", err)
	}
	return openDatabase(absolute, url.Values{"mode": {"ro"}})
}

// ReadIndex never initializes the database.
func ReadIndex(ctx context.Context, path, workspace string) ([]IndexEntry, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return (&Store{db: db}).ListIndex(ctx, workspace, false)
}

// ReadAllIndex lists unarchived sessions across all workspaces stored in path
// without initializing the database.
func ReadAllIndex(ctx context.Context, path string) ([]WorkspaceIndexEntry, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return (&Store{db: db}).ListAllIndex(ctx, false)
}

func openDatabase(absolute string, params url.Values) (*sql.DB, error) {
	filePath := filepath.ToSlash(absolute)
	if filepath.VolumeName(absolute) != "" {
		filePath = "/" + filePath
	}
	fileURL := url.URL{Scheme: "file", Path: filePath, RawQuery: params.Encode()}
	db, err := sql.Open("sqlite", fileURL.String())
	if err != nil {
		return nil, fmt.Errorf("open session database: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func Open(path string) (*Store, error) {
	params := url.Values{}
	params.Set("_busy_timeout", "5000")
	params.Set("_journal_mode", "WAL")
	params.Set("_synchronous", "FULL")
	params.Set("_txlock", "immediate")
	params.Set("_foreign_keys", "ON")
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve session database path: %w", err)
	}
	db, err := openDatabase(absolute, params)
	if err != nil {
		return nil, err
	}
	store, err := OpenWithDB(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(absolute, 0600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("secure session database permissions: %w", err)
	}
	return store, nil
}

// OpenWithDB initializes session and document tables on a caller-owned SQLite DB.
// The caller retains ownership of db and must close it when finished.
func OpenWithDB(db *sql.DB) (*Store, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, fmt.Errorf("begin session database initialization: %w", err)
	}
	var version int
	if err := tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("read session database version: %w", err)
	}
	switch version {
	case 0, currentSchemaVersion:
	case 22:
		// Old invocations have no evidence of the original target or its
		// retry policy. Preserve receipts without authorizing a replay.
		for _, stmt := range []string{
			`ALTER TABLE tool_invocations ADD COLUMN target_fingerprint TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE tool_invocations ADD COLUMN retry_allowed INTEGER NOT NULL DEFAULT 0 CHECK (retry_allowed IN (0, 1))`,
		} {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return nil, fmt.Errorf("upgrade tool invocation records: %w", err)
			}
		}
	default:
		_ = tx.Rollback()
		return nil, fmt.Errorf("unsupported session database schema version %d (expected %d)", version, currentSchemaVersion)
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS history_blocks (
			id BLOB PRIMARY KEY, body BLOB NOT NULL
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS history_pages (
			owner TEXT NOT NULL, start INTEGER NOT NULL, end_pos INTEGER NOT NULL,
			block BLOB NOT NULL REFERENCES history_blocks(id), origins BLOB NOT NULL,
			parent BLOB NOT NULL, digest BLOB NOT NULL, last_user INTEGER NOT NULL, last_origin BLOB NOT NULL,
			PRIMARY KEY(owner,start)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS history_block_refs ON history_pages(block)`,
		`CREATE TRIGGER IF NOT EXISTS release_history AFTER DELETE ON history_pages BEGIN
			DELETE FROM history_blocks WHERE id=old.block AND NOT EXISTS (
				SELECT 1 FROM history_pages WHERE block=old.block);
		END`,
		`CREATE TABLE IF NOT EXISTS execution_checkpoints(run_id TEXT PRIMARY KEY,execution_id TEXT NOT NULL,revision INTEGER NOT NULL,payload BLOB NOT NULL) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			workspace TEXT NOT NULL,
			updated_at INTEGER NOT NULL,
			data BLOB NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS sessions_workspace_updated ON sessions(workspace, updated_at DESC)`,
		`CREATE TABLE IF NOT EXISTS tool_invocations (
			run_id TEXT NOT NULL,
			invocation_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			execution_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			name TEXT NOT NULL,
			arguments BLOB NOT NULL,
			target_fingerprint TEXT NOT NULL,
			retry_allowed INTEGER NOT NULL CHECK (retry_allowed IN (0, 1)),
			status TEXT NOT NULL,
			output BLOB,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (run_id, invocation_id)
		)`,
		`CREATE INDEX IF NOT EXISTS tool_invocations_session ON tool_invocations(session_id, run_id)`,
		`CREATE TABLE IF NOT EXISTS task_changes (
 session_id TEXT NOT NULL, execution_id TEXT NOT NULL, path TEXT NOT NULL,
 entry BLOB, baseline BLOB, visible INTEGER NOT NULL,
 PRIMARY KEY(session_id,execution_id,path)
 ) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS queued_turn_inputs (
			session_id TEXT NOT NULL,
			queue_id TEXT NOT NULL,
			position INTEGER NOT NULL,
			execution_id TEXT NOT NULL,
			request BLOB NOT NULL,
			status TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, queue_id),
			UNIQUE (session_id, position),
			CHECK (status IN ('queued', 'active', 'paused'))
		)`,
		`CREATE INDEX IF NOT EXISTS queued_turn_inputs_session_status_position
			ON queued_turn_inputs(session_id, status, position)`,
		// Capture every admission (including a fork or follow-up) and status
		// change in the same statement, even for a crash takeover without an event.
		`CREATE TABLE IF NOT EXISTS execution_log (
		    seq INTEGER PRIMARY KEY AUTOINCREMENT,
		    session_id TEXT NOT NULL, execution_id TEXT NOT NULL,
		    status TEXT NOT NULL, created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS execution_by_session ON execution_log(session_id,seq)`,
		`CREATE INDEX IF NOT EXISTS execution_by_id ON execution_log(session_id,execution_id,seq)`,
		`CREATE TRIGGER IF NOT EXISTS log_admission AFTER INSERT ON queued_turn_inputs BEGIN
		    INSERT INTO execution_log(session_id,execution_id,status,created_at)
		    VALUES(new.session_id,new.execution_id,new.status,new.updated_at);
		END`,
		`CREATE TRIGGER IF NOT EXISTS log_transition AFTER UPDATE OF status ON queued_turn_inputs
		WHEN old.status <> new.status BEGIN
		    INSERT INTO execution_log(session_id,execution_id,status,created_at)
		    VALUES(new.session_id,new.execution_id,new.status,new.updated_at);
		END`,
		`CREATE TABLE IF NOT EXISTS usage_log(
		    seq INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL,
		    execution_id TEXT,agent_id TEXT,request_id TEXT,attempt INTEGER,payload BLOB,
		    UNIQUE(session_id,execution_id,agent_id,request_id,attempt)
		)`,
		`CREATE INDEX IF NOT EXISTS usage_by_session ON usage_log(session_id,seq)`,
		// Compare journal lengths independently of the usage projection. A
		// missing final record otherwise looks like a valid shorter replay.
		`CREATE TABLE IF NOT EXISTS journal_counts(session_id TEXT PRIMARY KEY,executions INTEGER NOT NULL DEFAULT 0,usage INTEGER NOT NULL DEFAULT 0) WITHOUT ROWID`,
		`CREATE TRIGGER IF NOT EXISTS count_executions AFTER INSERT ON execution_log BEGIN
          INSERT INTO journal_counts(session_id,executions) VALUES(new.session_id,1) ON CONFLICT(session_id) DO UPDATE SET executions=executions+1;
        END`,
		`CREATE TRIGGER IF NOT EXISTS count_usage AFTER INSERT ON usage_log BEGIN
          INSERT INTO journal_counts(session_id,usage) VALUES(new.session_id,1) ON CONFLICT(session_id) DO UPDATE SET usage=usage+1;
        END`,
		`CREATE TRIGGER IF NOT EXISTS remove_journal_counts AFTER DELETE ON sessions BEGIN DELETE FROM journal_counts WHERE session_id=old.id; END`,
		`CREATE TABLE IF NOT EXISTS runtime_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			payload BLOB NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS runtime_events_session_id
			ON runtime_events(session_id, id)`,
		`CREATE TABLE IF NOT EXISTS turn_results (
			session_id TEXT NOT NULL,
			execution_id TEXT NOT NULL,
			status TEXT NOT NULL,
			response BLOB,
			budget_reason TEXT NOT NULL DEFAULT '',
			model_failure BLOB,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, execution_id)
		)`,
		`CREATE TABLE IF NOT EXISTS turn_submission_dedup (
			session_id TEXT NOT NULL,
			submission_id TEXT NOT NULL,
			request_digest BLOB NOT NULL,
			result BLOB NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, submission_id)
		)`,
		`CREATE TABLE IF NOT EXISTS session_documents (
			session_id TEXT NOT NULL,
			namespace TEXT NOT NULL,
			doc_key TEXT NOT NULL,
			version INTEGER NOT NULL,
			data BLOB NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, namespace, doc_key)
		)`,
		commandHeaderIndex,
		commandOwnerIndex,
		`CREATE TABLE IF NOT EXISTS session_document_receipts (
			session_id TEXT NOT NULL,
			namespace TEXT NOT NULL,
			doc_key TEXT NOT NULL,
			receipt_key TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, namespace, doc_key, receipt_key)
		)`,
		`CREATE TABLE IF NOT EXISTS resume_inputs (
			session_id TEXT NOT NULL,
			run_id TEXT NOT NULL,
			invocation_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			payload BLOB NOT NULL,
			digest BLOB NOT NULL,
			consumed INTEGER NOT NULL DEFAULT 0 CHECK (consumed IN (0, 1)),
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, run_id, invocation_id, call_id)
		)`,
		`CREATE TABLE IF NOT EXISTS execution_token_budgets (
			execution_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			token_limit INTEGER NOT NULL CHECK (token_limit >= 0),
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS execution_token_budgets_session ON execution_token_budgets(session_id)`,
		`CREATE TABLE IF NOT EXISTS execution_token_reservations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			execution_id TEXT NOT NULL,
			reserved_tokens INTEGER NOT NULL CHECK (reserved_tokens >= 0),
			actual_tokens INTEGER CHECK (actual_tokens >= 0),
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS execution_token_reservations_execution ON execution_token_reservations(execution_id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("initialize session database: %w", err)
		}
	}
	if version != currentSchemaVersion {
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("set session database version: %w", err)
		}
	}
	store := &Store{db: db}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit session database initialization: %w", err)
	}
	return store, nil
}
