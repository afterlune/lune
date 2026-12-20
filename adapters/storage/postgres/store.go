// Package postgres implements storage.SessionStore, storage.GraphStore, and
// storage.LeaseGuard backed by a single PostgreSQL database with DB-enforced
// lease_epoch fencing.
package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultLeaseTTL  = 30 * time.Second
	migrationLockID  = int64(781920411)
	sessionRunPrefix = "lune-session-"
)

// Config configures the PostgreSQL cluster store and lease guard.
type Config struct {
	DSN           string
	Pool          *pgxpool.Pool
	WorkerID      string
	LeaseTTL      time.Duration
	RenewInterval time.Duration
}

// Store implements SessionStore, GraphStore, and LeaseGuard against one
// PostgreSQL database so session metadata, queues, approvals, tool receipts,
// durable events, and luneGraph checkpoints commit in the same ACID database.
type Store struct {
	pool          *pgxpool.Pool
	ownPool       bool
	workerID      string
	leaseTTL      time.Duration
	renewInterval time.Duration
}

var (
	_ storage.SessionStore = (*Store)(nil)
	_ storage.LeaseGuard   = (*Store)(nil)
)

// Open connects (or wraps cfg.Pool), runs idempotent schema migrations, and returns a Store.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pool := cfg.Pool
	ownPool := false
	if pool == nil {
		if strings.TrimSpace(cfg.DSN) == "" {
			return nil, errors.New("postgres DSN or pool is required")
		}
		var err error
		pool, err = pgxpool.New(ctx, cfg.DSN)
		if err != nil {
			return nil, fmt.Errorf("open postgres pool: %w", err)
		}
		ownPool = true
	}
	if err := pool.Ping(ctx); err != nil {
		if ownPool {
			pool.Close()
		}
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	workerID := strings.TrimSpace(cfg.WorkerID)
	if workerID == "" {
		var buf [8]byte
		if _, err := rand.Read(buf[:]); err != nil {
			if ownPool {
				pool.Close()
			}
			return nil, fmt.Errorf("generate worker id: %w", err)
		}
		workerID = "pg-worker-" + hex.EncodeToString(buf[:])
	}

	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	renewInterval := cfg.RenewInterval
	if renewInterval <= 0 {
		renewInterval = leaseTTL / 3
		if renewInterval < 25*time.Millisecond {
			renewInterval = 25 * time.Millisecond
		}
	}

	s := &Store{
		pool:          pool,
		ownPool:       ownPool,
		workerID:      workerID,
		leaseTTL:      leaseTTL,
		renewInterval: renewInterval,
	}
	if err := s.migrate(ctx); err != nil {
		if ownPool {
			pool.Close()
		}
		return nil, err
	}
	return s, nil
}

// WorkerID returns this Store instance's lease owner identifier.
func (s *Store) WorkerID() string {
	if s == nil {
		return ""
	}
	return s.workerID
}

// Close closes the underlying pool if Open created it.
func (s *Store) Close() error {
	if s == nil || !s.ownPool || s.pool == nil {
		return nil
	}
	s.pool.Close()
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin postgres schema migration: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockID); err != nil {
		return fmt.Errorf("acquire postgres schema lock: %w", err)
	}

	statements := []string{
		`CREATE TABLE IF NOT EXISTS session_leases (
			session_id TEXT PRIMARY KEY,
			owner_id TEXT NOT NULL,
			lease_epoch BIGINT NOT NULL DEFAULT 0,
			expires_at TIMESTAMPTZ NOT NULL,
			updated_at TIMESTAMPTZ NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			workspace TEXT NOT NULL,
			updated_at BIGINT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			archived BOOLEAN NOT NULL DEFAULT FALSE,
			data BYTEA NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS sessions_workspace_updated ON sessions (workspace, updated_at DESC, id DESC)`,
		`CREATE TABLE IF NOT EXISTS tool_invocations (
			run_id TEXT NOT NULL,
			invocation_id TEXT NOT NULL,
			session_id TEXT NOT NULL,
			execution_id TEXT NOT NULL DEFAULT '',
			agent_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			name TEXT NOT NULL,
			arguments BYTEA NOT NULL,
			status TEXT NOT NULL,
			output BYTEA,
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (run_id, invocation_id)
		)`,
		`CREATE INDEX IF NOT EXISTS tool_invocations_session ON tool_invocations (session_id, run_id)`,
		`CREATE TABLE IF NOT EXISTS queued_turn_inputs (
			session_id TEXT NOT NULL,
			queue_id TEXT NOT NULL,
			position BIGINT NOT NULL,
			execution_id TEXT NOT NULL,
			request BYTEA NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('queued', 'active', 'paused')),
			created_at BIGINT NOT NULL,
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, queue_id),
			UNIQUE (session_id, position)
		)`,
		`CREATE INDEX IF NOT EXISTS queued_turn_inputs_session_status_position ON queued_turn_inputs (session_id, status, position)`,
		`CREATE TABLE IF NOT EXISTS runtime_events (
			id BIGSERIAL PRIMARY KEY,
			session_id TEXT NOT NULL,
			payload BYTEA NOT NULL,
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS runtime_events_session_id ON runtime_events (session_id, id)`,
		`CREATE TABLE IF NOT EXISTS session_goals (
			session_id TEXT PRIMARY KEY,
			goal_id TEXT NOT NULL UNIQUE,
			data BYTEA NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS goal_usage (
			goal_id TEXT NOT NULL,
			request_key TEXT NOT NULL,
			PRIMARY KEY (goal_id, request_key)
		)`,
		`CREATE TABLE IF NOT EXISTS turn_results (
			session_id TEXT NOT NULL,
			execution_id TEXT NOT NULL,
			status TEXT NOT NULL,
			response BYTEA,
			model_failure BYTEA,
			budget_reason TEXT NOT NULL DEFAULT '',
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, execution_id)
		)`,
		`CREATE TABLE IF NOT EXISTS turn_submission_dedup (
			session_id TEXT NOT NULL,
			submission_id TEXT NOT NULL,
			request_digest BYTEA NOT NULL,
			result BYTEA NOT NULL,
			created_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, submission_id)
		)`,
		`CREATE TABLE IF NOT EXISTS user_question_drafts (
			session_id TEXT NOT NULL,
			run_id TEXT NOT NULL,
			invocation_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			payload BYTEA NOT NULL,
			PRIMARY KEY (session_id, run_id, invocation_id, call_id)
		)`,
		`CREATE TABLE IF NOT EXISTS session_documents (
			session_id TEXT NOT NULL,
			namespace TEXT NOT NULL,
			doc_key TEXT NOT NULL,
			version BIGINT NOT NULL,
			data BYTEA NOT NULL,
			updated_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, namespace, doc_key)
		)`,
		`CREATE TABLE IF NOT EXISTS session_document_receipts (
			session_id TEXT NOT NULL,
			namespace TEXT NOT NULL,
			doc_key TEXT NOT NULL,
			receipt_key TEXT NOT NULL,
			created_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, namespace, doc_key, receipt_key)
		)`,
		`CREATE TABLE IF NOT EXISTS graph_resume_inputs (
			session_id TEXT NOT NULL,
			run_id TEXT NOT NULL,
			invocation_id TEXT NOT NULL,
			call_id TEXT NOT NULL,
			payload BYTEA NOT NULL,
			digest BYTEA NOT NULL,
			consumed SMALLINT NOT NULL DEFAULT 0 CHECK (consumed IN (0, 1)),
			created_at BIGINT NOT NULL,
			PRIMARY KEY (session_id, run_id, invocation_id, call_id)
		)`,
		`CREATE TABLE IF NOT EXISTS commands (
			seq BIGSERIAL,
			session_id TEXT NOT NULL,
			id TEXT NOT NULL,
			execution_id TEXT NOT NULL,
			data BYTEA NOT NULL,
			PRIMARY KEY (session_id, id)
		)`,
		`CREATE INDEX IF NOT EXISTS commands_session_seq ON commands (session_id, seq)`,
		`CREATE TABLE IF NOT EXISTS execution_token_budgets (
			execution_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			token_limit BIGINT NOT NULL CHECK (token_limit >= 0),
			updated_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS execution_token_budgets_session ON execution_token_budgets (session_id)`,
		`CREATE TABLE IF NOT EXISTS execution_token_reservations (
			id BIGSERIAL PRIMARY KEY,
			execution_id TEXT NOT NULL,
			reserved_tokens BIGINT NOT NULL CHECK (reserved_tokens >= 0),
			actual_tokens BIGINT CHECK (actual_tokens >= 0),
			created_at BIGINT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS execution_token_reservations_execution ON execution_token_reservations (execution_id)`,
		`CREATE TABLE IF NOT EXISTS graph_checkpoints (
			run_id TEXT PRIMARY KEY,
			machine_id TEXT NOT NULL,
			revision TEXT NOT NULL,
			payload BYTEA NOT NULL,
			final BYTEA
		)`,
		`CREATE TABLE IF NOT EXISTS graph_invocations (
			run_id TEXT NOT NULL REFERENCES graph_checkpoints(run_id) ON DELETE CASCADE,
			id TEXT NOT NULL,
			metadata BYTEA NOT NULL,
			state BYTEA NOT NULL,
			PRIMARY KEY (run_id, id)
		)`,
		`CREATE TABLE IF NOT EXISTS graph_groups (
			run_id TEXT NOT NULL REFERENCES graph_checkpoints(run_id) ON DELETE CASCADE,
			id TEXT NOT NULL,
			payload BYTEA NOT NULL,
			PRIMARY KEY (run_id, id)
		)`,
	}

	for _, stmt := range statements {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("apply postgres schema migration: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit postgres schema migration: %w", err)
	}
	return nil
}

func advisoryLockSessionTx(ctx context.Context, tx pgx.Tx, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, sessionID); err != nil {
		return fmt.Errorf("lock session %q: %w", sessionID, err)
	}
	return nil
}

// checkLeaseFenceTx verifies the required fencing epoch carried on ctx against the
// active database lease row. Holding FOR SHARE prevents concurrent takeover
// from incrementing lease_epoch until this transaction commits.
func checkLeaseFenceTx(ctx context.Context, tx pgx.Tx, sessionID string) error {
	epoch, ok := storage.LeaseEpochFromContext(ctx)
	if !ok || sessionID == "" {
		return fmt.Errorf("%w: missing lease epoch for session %q", storage.ErrLeaseLost, sessionID)
	}
	var dbEpoch int64
	var ownerID string
	var expired bool
	err := tx.QueryRow(ctx, `
		SELECT lease_epoch, owner_id, (expires_at <= clock_timestamp())
		FROM session_leases
		WHERE session_id = $1
		FOR SHARE
	`, sessionID).Scan(&dbEpoch, &ownerID, &expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no lease record for session %q", storage.ErrLeaseLost, sessionID)
	}
	if err != nil {
		return fmt.Errorf("check session lease fence: %w", err)
	}
	if ownerID == "" || expired || dbEpoch != epoch {
		return fmt.Errorf("%w: lease epoch %d superseded by %d (owner=%q expired=%t)", storage.ErrLeaseLost, epoch, dbEpoch, ownerID, expired)
	}
	return nil
}

func sessionIDFromRunID(runID string) string {
	return strings.TrimPrefix(runID, sessionRunPrefix)
}

func extractSessionMeta(data json.RawMessage) (title string, archived bool) {
	var meta struct {
		Title    string `json:"title"`
		Archived bool   `json:"archived"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", false
	}
	return meta.Title, meta.Archived
}
