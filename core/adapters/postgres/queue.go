package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
)

func (s *Store) EnqueueTurn(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage) (storage.QueuedTurn, int64, error) {
	queued, cursor, _, _, err := s.EnqueueTurnIdempotent(ctx, queued, event, "", nil, nil)
	return queued, cursor, err
}

func (s *Store) TurnSubmission(ctx context.Context, sessionID, submissionID string, digest []byte) ([]byte, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" || submissionID == "" || len(digest) == 0 {
		return nil, false, errors.New("store, session id, submission id, and digest are required")
	}
	var savedDigest, result []byte
	err := s.pool.QueryRow(ctx, `
		SELECT request_digest, result FROM turn_submission_dedup
		WHERE session_id = $1 AND submission_id = $2
	`, sessionID, submissionID).Scan(&savedDigest, &result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load turn submission: %w", err)
	}
	if !bytes.Equal(savedDigest, digest) {
		return nil, false, storage.ErrSubmissionConflict
	}
	return append([]byte(nil), result...), true, nil
}

func (s *Store) EnqueueTurnIdempotent(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	return s.EnqueueTurnIdempotentWithAnalysis(ctx, queued, event, submissionID, digest, encodeResult, nil)
}

func (s *Store) EnqueueTurnIdempotentWithAnalysis(ctx context.Context, queued storage.QueuedTurn, event json.RawMessage, submissionID string, digest []byte, encodeResult func(storage.QueuedTurn) ([]byte, error), analysis json.RawMessage) (storage.QueuedTurn, int64, []byte, bool, error) {
	if s == nil || s.pool == nil {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("postgres session store is not open")
	}
	if queued.SessionID == "" || queued.QueueID == "" || queued.ExecutionID == "" || !json.Valid(queued.Request) || !json.Valid(event) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session id, queue id, execution id, and valid input/event JSON are required")
	}
	if submissionID != "" && (len(digest) == 0 || encodeResult == nil) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission digest and result encoder are required")
	}
	if len(analysis) > 0 && !json.Valid(analysis) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("analysis metadata must be valid JSON")
	}
	if queued.Status == "" {
		queued.Status = storage.QueuedTurnQueued
	}
	if queued.Status != storage.QueuedTurnQueued {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("new queued turn status must be %q", storage.QueuedTurnQueued)
	}
	now := time.Now()
	queued.CreatedAt = now
	queued.UpdatedAt = now

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("begin queued turn transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, queued.SessionID); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}

	// New client submissions do not need a lease. A worker enqueuing
	// follow-up work must still own its captured epoch.
	if _, hasLease := storage.LeaseEpochFromContext(ctx); hasLease {
		if err := checkLeaseFenceTx(ctx, tx, queued.SessionID); err != nil {
			return storage.QueuedTurn{}, 0, nil, false, err
		}
	}

	if submissionID != "" {
		var savedDigest, savedResult []byte
		err := tx.QueryRow(ctx, `
			SELECT request_digest, result FROM turn_submission_dedup
			WHERE session_id = $1 AND submission_id = $2
		`, queued.SessionID, submissionID).Scan(&savedDigest, &savedResult)
		if err == nil {
			if !bytes.Equal(savedDigest, digest) {
				return storage.QueuedTurn{}, 0, nil, false, storage.ErrSubmissionConflict
			}
			return storage.QueuedTurn{}, 0, append([]byte(nil), savedResult...), true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("check turn submission: %w", err)
		}
	}

	if len(analysis) > 0 {
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 FOR UPDATE`, queued.SessionID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("session %q does not exist", queued.SessionID)
		}
		if err != nil {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("load session for analysis metadata: %w", err)
		}
		nextData, err := setJSONFields(raw, map[string]json.RawMessage{"analysis": analysis})
		if err != nil {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("encode analysis metadata: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET data = $1, updated_at = $2 WHERE id = $3`,
			nextData, now.UnixNano(), queued.SessionID); err != nil {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("persist analysis metadata: %w", err)
		}
	}

	if queued.Position < 0 {
		if err := tx.QueryRow(ctx, `SELECT coalesce(MIN(position), 0) - 1 FROM queued_turn_inputs WHERE session_id = $1`, queued.SessionID).Scan(&queued.Position); err != nil {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("allocate queue position: %w", err)
		}
	} else if err := tx.QueryRow(ctx, `SELECT coalesce(MAX(position), 0) + 1 FROM queued_turn_inputs WHERE session_id = $1`, queued.SessionID).Scan(&queued.Position); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("allocate queue position: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO queued_turn_inputs (session_id, queue_id, position, execution_id, request, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, queued.SessionID, queued.QueueID, queued.Position, queued.ExecutionID, []byte(queued.Request), queued.Status, now.UnixNano(), now.UnixNano()); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("enqueue turn: %w", err)
	}

	cursor, err := appendRuntimeEventTx(ctx, tx, queued.SessionID, event, now)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}

	var savedResult []byte
	if submissionID != "" {
		savedResult, err = encodeResult(queued)
		if err != nil {
			return storage.QueuedTurn{}, 0, nil, false, err
		}
		if !json.Valid(savedResult) {
			return storage.QueuedTurn{}, 0, nil, false, errors.New("submission result encoder returned invalid JSON")
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO turn_submission_dedup (session_id, submission_id, request_digest, result, created_at)
			VALUES ($1, $2, $3, $4, $5)
		`, queued.SessionID, submissionID, digest, savedResult, now.UnixNano()); err != nil {
			return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("store turn submission result: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("commit queued turn: %w", err)
	}
	return queued, cursor, savedResult, false, nil
}

func (s *Store) ReplaceHistoryAndEnqueueTurn(ctx context.Context, queued storage.QueuedTurn, workspace string, event json.RawMessage, submissionID string, submissionDigest []byte, expectedHistoryDigest string, history json.RawMessage, encodeResult func(storage.QueuedTurn) ([]byte, error)) (storage.QueuedTurn, int64, []byte, bool, error) {
	if s == nil || s.pool == nil || ctx == nil {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("postgres session store and context are required")
	}
	if queued.SessionID == "" || workspace == "" || queued.QueueID == "" || queued.ExecutionID == "" || !json.Valid(queued.Request) || !json.Valid(event) || !json.Valid(history) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session identity, valid turn/event JSON, and valid replacement history are required")
	}
	if submissionID == "" || len(submissionDigest) == 0 || expectedHistoryDigest == "" || encodeResult == nil {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission identity, digests, and result encoder are required")
	}
	if queued.Status == "" {
		queued.Status = storage.QueuedTurnQueued
	}
	if queued.Status != storage.QueuedTurnQueued {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("new queued turn status must be %q", storage.QueuedTurnQueued)
	}
	now := time.Now()
	queued.CreatedAt, queued.UpdatedAt = now, now

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("begin atomic history replacement: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, queued.SessionID); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}

	var savedDigest, savedResult []byte
	err = tx.QueryRow(ctx, `
		SELECT request_digest, result FROM turn_submission_dedup
		WHERE session_id = $1 AND submission_id = $2
	`, queued.SessionID, submissionID).Scan(&savedDigest, &savedResult)
	if err == nil {
		if !bytes.Equal(savedDigest, submissionDigest) {
			return storage.QueuedTurn{}, 0, nil, false, storage.ErrSubmissionConflict
		}
		return storage.QueuedTurn{}, 0, append([]byte(nil), savedResult...), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("check replacement submission: %w", err)
	}

	var originalData []byte
	err = tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 AND workspace = $2 FOR UPDATE`, queued.SessionID, workspace).Scan(&originalData)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("session %q does not exist in workspace", queued.SessionID)
	}
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("load session for history replacement: %w", err)
	}
	var savedSession struct {
		History json.RawMessage `json:"history"`
	}
	if err := json.Unmarshal(originalData, &savedSession); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("decode session history for replacement: %w", err)
	}
	if len(savedSession.History) == 0 {
		savedSession.History = json.RawMessage("null")
	}
	currentHistoryDigest := fmt.Sprintf("%x", sha256.Sum256(savedSession.History))
	if currentHistoryDigest != expectedHistoryDigest {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session history changed; preview the edit again")
	}

	nextData, err := setJSONFields(originalData, map[string]json.RawMessage{
		"history":           history,
		"model_context":     json.RawMessage("null"),
		"model_context_key": json.RawMessage(`""`),
		"agent_context":     json.RawMessage("null"),
	})
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("encode replacement history: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE sessions SET data = $1, updated_at = $2
		WHERE id = $3 AND workspace = $4 AND data = $5
	`, nextData, now.UnixNano(), queued.SessionID, workspace, originalData)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("replace session history: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("session changed while replacing history; retry the edit")
	}

	if err := tx.QueryRow(ctx, `SELECT coalesce(MAX(position), 0) + 1 FROM queued_turn_inputs WHERE session_id = $1`, queued.SessionID).Scan(&queued.Position); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("allocate replacement turn position: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO queued_turn_inputs (session_id, queue_id, position, execution_id, request, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, queued.SessionID, queued.QueueID, queued.Position, queued.ExecutionID, []byte(queued.Request), queued.Status, now.UnixNano(), now.UnixNano()); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("enqueue replacement turn: %w", err)
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, queued.SessionID, event, now)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	result, err := encodeResult(queued)
	if err != nil {
		return storage.QueuedTurn{}, 0, nil, false, err
	}
	if !json.Valid(result) {
		return storage.QueuedTurn{}, 0, nil, false, errors.New("submission result encoder returned invalid JSON")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO turn_submission_dedup (session_id, submission_id, request_digest, result, created_at)
		VALUES ($1, $2, $3, $4, $5)
	`, queued.SessionID, submissionID, submissionDigest, result, now.UnixNano()); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("store replacement submission result: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.QueuedTurn{}, 0, nil, false, fmt.Errorf("commit history replacement and turn: %w", err)
	}
	return queued, cursor, result, false, nil
}

func (s *Store) ClaimNextQueuedTurn(ctx context.Context, sessionID string) (storage.QueuedTurn, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" {
		return storage.QueuedTurn{}, false, errors.New("postgres session store and session id are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("begin queued turn claim: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return storage.QueuedTurn{}, false, err
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return storage.QueuedTurn{}, false, err
	}

	var queued storage.QueuedTurn
	var request []byte
	var createdAt, updatedAt int64
	err = tx.QueryRow(ctx, `
		SELECT q.session_id, q.queue_id, q.position, q.execution_id, q.request, q.status, q.created_at, q.updated_at
		FROM queued_turn_inputs q
		WHERE q.session_id = $1 AND q.status = $2
		  AND NOT EXISTS (
			SELECT 1 FROM queued_turn_inputs x
			WHERE x.session_id = q.session_id AND x.status IN ($3, $4)
		  )
		ORDER BY position LIMIT 1
	`, sessionID, storage.QueuedTurnQueued, storage.QueuedTurnActive, storage.QueuedTurnPaused).
		Scan(&queued.SessionID, &queued.QueueID, &queued.Position, &queued.ExecutionID, &request, &queued.Status, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, false, nil
	}
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("load next queued turn: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET status = $1, updated_at = $2
		WHERE session_id = $3 AND queue_id = $4 AND status = $5
	`, storage.QueuedTurnActive, time.Now().UnixNano(), sessionID, queued.QueueID, storage.QueuedTurnQueued)
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("claim queued turn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return storage.QueuedTurn{}, false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("commit queued turn claim: %w", err)
	}
	queued.Request = append(json.RawMessage(nil), request...)
	queued.Status = storage.QueuedTurnActive
	queued.CreatedAt = time.Unix(0, createdAt)
	queued.UpdatedAt = time.Now()
	return queued, true, nil
}

func (s *Store) QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error) {
	if s == nil || s.pool == nil || sessionID == "" {
		return nil, errors.New("postgres session store and session id are required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 ORDER BY position
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list queued turns: %w", err)
	}
	defer rows.Close()

	var queued []storage.QueuedTurn
	for rows.Next() {
		var item storage.QueuedTurn
		var request []byte
		var createdAt, updatedAt int64
		if err := rows.Scan(&item.SessionID, &item.QueueID, &item.Position, &item.ExecutionID, &request, &item.Status, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("read queued turn: %w", err)
		}
		item.Request = append(json.RawMessage(nil), request...)
		item.CreatedAt = time.Unix(0, createdAt)
		item.UpdatedAt = time.Unix(0, updatedAt)
		queued = append(queued, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read queued turns: %w", err)
	}
	return queued, nil
}

func (s *Store) QueuedTurnByExecutionID(ctx context.Context, sessionID, executionID string) (storage.QueuedTurn, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" || executionID == "" {
		return storage.QueuedTurn{}, false, errors.New("postgres session store, session id, and execution id are required")
	}
	var queued storage.QueuedTurn
	var request []byte
	var createdAt, updatedAt int64
	err := s.pool.QueryRow(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 AND execution_id = $2 LIMIT 1
	`, sessionID, executionID).
		Scan(&queued.SessionID, &queued.QueueID, &queued.Position, &queued.ExecutionID, &request, &queued.Status, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, false, nil
	}
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("load queued turn by execution id: %w", err)
	}
	queued.Request = append(json.RawMessage(nil), request...)
	queued.CreatedAt = time.Unix(0, createdAt)
	queued.UpdatedAt = time.Unix(0, updatedAt)
	return queued, true, nil
}

func (s *Store) SetQueuedTurnStatus(ctx context.Context, sessionID, queueID, status string) error {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" {
		return errors.New("postgres session store, session id, and queue id are required")
	}
	if status != storage.QueuedTurnQueued && status != storage.QueuedTurnActive && status != storage.QueuedTurnPaused {
		return fmt.Errorf("unsupported queued turn status %q", status)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET status = $1, updated_at = $2
		WHERE session_id = $3 AND queue_id = $4
	`, status, time.Now().UnixNano(), sessionID, queueID)
	if err != nil {
		return fmt.Errorf("update queued turn status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	return tx.Commit(ctx)
}

func (s *Store) SetQueuedTurnWithEvent(ctx context.Context, sessionID, queueID, status string, request, event json.RawMessage) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || !json.Valid(request) || !json.Valid(event) {
		return 0, errors.New("postgres session store, session id, queue id, and valid request/event JSON are required")
	}
	if status != storage.QueuedTurnQueued && status != storage.QueuedTurnActive && status != storage.QueuedTurnPaused {
		return 0, fmt.Errorf("unsupported queued turn status %q", status)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin queued turn update: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET status = $1, request = $2, updated_at = $3
		WHERE session_id = $4 AND queue_id = $5
	`, status, []byte(request), time.Now().UnixNano(), sessionID, queueID)
	if err != nil {
		return 0, fmt.Errorf("update queued turn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	if status == storage.QueuedTurnQueued {
		if _, err := tx.Exec(ctx, `
			DELETE FROM turn_results WHERE session_id = $1 AND execution_id = (
				SELECT execution_id FROM queued_turn_inputs WHERE session_id = $2 AND queue_id = $3
			)
		`, sessionID, sessionID, queueID); err != nil {
			return 0, fmt.Errorf("clear paused turn result: %w", err)
		}
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit queued turn update: %w", err)
	}
	return cursor, nil
}

func (s *Store) PauseQueuedTurn(ctx context.Context, sessionID, queueID, executionID, status string, event json.RawMessage) (int64, error) {
	return s.PauseQueuedTurnWithReason(ctx, sessionID, queueID, executionID, status, "", event, nil)
}

func (s *Store) PauseQueuedTurnWithReason(ctx context.Context, sessionID, queueID, executionID, status, budgetReason string, event, modelFailure json.RawMessage) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || executionID == "" || status == "" || !json.Valid(event) {
		return 0, errors.New("postgres session store, turn identity, status, and valid event JSON are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin paused turn update: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET status = $1, updated_at = $2
		WHERE session_id = $3 AND queue_id = $4 AND execution_id = $5
	`, storage.QueuedTurnPaused, time.Now().UnixNano(), sessionID, queueID, executionID)
	if err != nil {
		return 0, fmt.Errorf("pause queued turn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	if err := upsertTurnResultTx(ctx, tx, sessionID, executionID, status, nil, time.Now(), budgetReason); err != nil {
		return 0, err
	}
	if len(modelFailure) > 0 {
		if !json.Valid(modelFailure) {
			return 0, errors.New("invalid model failure JSON")
		}
		if _, err := tx.Exec(ctx, `
			UPDATE turn_results SET model_failure = $1 WHERE session_id = $2 AND execution_id = $3
		`, []byte(modelFailure), sessionID, executionID); err != nil {
			return 0, err
		}
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit paused turn update: %w", err)
	}
	return cursor, nil
}

func (s *Store) InjectQueuedTurn(ctx context.Context, parent, child storage.QueuedTurn, updatedParent, event json.RawMessage) error {
	if parent.SessionID == "" || parent.SessionID != child.SessionID || !json.Valid(updatedParent) || !json.Valid(event) {
		return errors.New("invalid steering input")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, parent.SessionID); err != nil {
		return err
	}
	now := time.Now()
	result, err := tx.Exec(ctx, `UPDATE queued_turn_inputs SET request=$1, updated_at=$2
        WHERE session_id=$3 AND execution_id=$4 AND status=$5 AND request=$6`, []byte(updatedParent), now.UnixNano(), parent.SessionID, parent.ExecutionID, storage.QueuedTurnActive, []byte(parent.Request))
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return errors.New("steering parent changed")
	}
	result, err = tx.Exec(ctx, `DELETE FROM queued_turn_inputs
        WHERE session_id=$1 AND queue_id=$2 AND execution_id=$3 AND status=$4 AND request=$5`, child.SessionID, child.QueueID, child.ExecutionID, storage.QueuedTurnQueued, []byte(child.Request))
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return errors.New("steering input changed")
	}
	if err := upsertTurnResultTx(ctx, tx, child.SessionID, child.ExecutionID, "completed", nil, now); err != nil {
		return err
	}
	if _, err := appendRuntimeEventTx(ctx, tx, child.SessionID, event, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompleteQueuedTurn(ctx context.Context, sessionID, queueID, executionID, status string, response, history, modelContext json.RawMessage, contextKey string, event json.RawMessage, agentContext json.RawMessage) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || executionID == "" || status == "" || !json.Valid(event) {
		return 0, errors.New("postgres session store, turn identity, status, and valid event JSON are required")
	}
	if len(response) > 0 && !json.Valid(response) || len(history) > 0 && !json.Valid(history) || len(modelContext) > 0 && !json.Valid(modelContext) || len(agentContext) > 0 && !json.Valid(agentContext) {
		return 0, errors.New("turn response and conversation must be valid JSON")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin turn completion: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	if len(history) > 0 {
		if len(agentContext) == 0 {
			agentContext = json.RawMessage("null")
		}
		if len(modelContext) == 0 {
			modelContext = json.RawMessage("null")
		}
		if bytes.Equal(history, modelContext) {
			modelContext = json.RawMessage("null")
			contextKey = ""
		}
		encodedKey, err := json.Marshal(contextKey)
		if err != nil {
			return 0, err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT data FROM sessions WHERE id = $1 FOR UPDATE`, sessionID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("session %q does not exist", sessionID)
		}
		if err != nil {
			return 0, fmt.Errorf("load session %q for turn completion: %w", sessionID, err)
		}
		nextData, err := setJSONFields(raw, map[string]json.RawMessage{
			"history":           history,
			"model_context":     modelContext,
			"model_context_key": encodedKey,
			"agent_context":     agentContext,
		})
		if err != nil {
			return 0, fmt.Errorf("encode completed conversation for session %q: %w", sessionID, err)
		}
		if _, err := tx.Exec(ctx, `UPDATE sessions SET data = $1, updated_at = $2 WHERE id = $3`,
			nextData, time.Now().UnixNano(), sessionID); err != nil {
			return 0, fmt.Errorf("persist completed conversation for session %q: %w", sessionID, err)
		}
	}

	if err := upsertTurnResultTx(ctx, tx, sessionID, executionID, status, response, time.Now()); err != nil {
		return 0, err
	}
	if status == "failed" {
		var finished struct {
			ModelFailure json.RawMessage `json:"modelFailure"`
		}
		if json.Unmarshal(event, &finished) == nil && len(finished.ModelFailure) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE turn_results SET model_failure = $1 WHERE session_id = $2 AND execution_id = $3`,
				[]byte(finished.ModelFailure), sessionID, executionID); err != nil {
				return 0, fmt.Errorf("persist terminal model failure: %w", err)
			}
		}
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM queued_turn_inputs WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3 AND ($4 <> 'discarded' OR status = 'paused')
	`, sessionID, queueID, executionID, status)
	if err != nil {
		return 0, fmt.Errorf("remove completed turn from queue: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit turn completion: %w", err)
	}
	return cursor, nil
}

func (s *Store) DiscardQueuedTurn(ctx context.Context, sessionID, queueID, executionID, status string, event json.RawMessage) (bool, int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || executionID == "" || status == "" || !json.Valid(event) {
		return false, 0, errors.New("postgres session store, turn identity, status, and valid event JSON are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, 0, fmt.Errorf("begin queued turn discard: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return false, 0, err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM queued_turn_inputs
		WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3 AND status = $4
	`, sessionID, queueID, executionID, storage.QueuedTurnPaused)
	if err != nil {
		return false, 0, fmt.Errorf("discard paused turn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, 0, nil
	}
	if err := upsertTurnResultTx(ctx, tx, sessionID, executionID, status, nil, time.Now()); err != nil {
		return false, 0, err
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now())
	if err != nil {
		return false, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, 0, fmt.Errorf("commit paused turn discard: %w", err)
	}
	return true, cursor, nil
}

func (s *Store) SetQueuedTurnStatusWithEvent(ctx context.Context, sessionID, queueID, status string, event json.RawMessage) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || !json.Valid(event) {
		return 0, errors.New("postgres session store, session id, queue id, and valid event JSON are required")
	}
	if status != storage.QueuedTurnQueued && status != storage.QueuedTurnActive && status != storage.QueuedTurnPaused {
		return 0, fmt.Errorf("unsupported queued turn status %q", status)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin queued turn status event: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET status = $1, updated_at = $2
		WHERE session_id = $3 AND queue_id = $4
	`, status, time.Now().UnixNano(), sessionID, queueID)
	if err != nil {
		return 0, fmt.Errorf("update queued turn status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, fmt.Errorf("queued turn %q does not exist in session %q", queueID, sessionID)
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, event, time.Now())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit queued turn status event: %w", err)
	}
	return cursor, nil
}

func (s *Store) CancelQueuedTurns(ctx context.Context, sessionID, status string, event func(storage.QueuedTurn) json.RawMessage) ([]storage.QueuedTurn, error) {
	if s == nil || s.pool == nil || sessionID == "" || status == "" || event == nil {
		return nil, errors.New("postgres session store, session id, status, and event factory are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin queued turn batch cancellation: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 AND status = $2 ORDER BY position
	`, sessionID, storage.QueuedTurnQueued)
	if err != nil {
		return nil, fmt.Errorf("list queued turns to cancel: %w", err)
	}
	var queued []storage.QueuedTurn
	for rows.Next() {
		var item storage.QueuedTurn
		var request []byte
		var createdAt, updatedAt int64
		if err := rows.Scan(&item.SessionID, &item.QueueID, &item.Position, &item.ExecutionID, &request, &item.Status, &createdAt, &updatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read queued turn to cancel: %w", err)
		}
		item.Request = append(json.RawMessage(nil), request...)
		item.CreatedAt = time.Unix(0, createdAt)
		item.UpdatedAt = time.Unix(0, updatedAt)
		queued = append(queued, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read queued turns to cancel: %w", err)
	}

	now := time.Now()
	cancelled := make([]storage.QueuedTurn, 0, len(queued))
	for _, item := range queued {
		tag, err := tx.Exec(ctx, `
			DELETE FROM queued_turn_inputs
			WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3 AND status = $4
		`, sessionID, item.QueueID, item.ExecutionID, storage.QueuedTurnQueued)
		if err != nil {
			return nil, fmt.Errorf("cancel queued turn %q: %w", item.ExecutionID, err)
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		cancelled = append(cancelled, item)
		if err := upsertTurnResultTx(ctx, tx, sessionID, item.ExecutionID, status, nil, now); err != nil {
			return nil, err
		}
		payload := event(item)
		if !json.Valid(payload) {
			return nil, fmt.Errorf("queued turn cancellation event for %q is invalid JSON", item.ExecutionID)
		}
		if _, err := appendRuntimeEventTx(ctx, tx, sessionID, payload, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit queued turn batch cancellation: %w", err)
	}
	return cancelled, nil
}

func (s *Store) CancelQueuedTurn(ctx context.Context, sessionID, executionID, status string, event func(storage.QueuedTurn) json.RawMessage) (storage.QueuedTurn, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" || executionID == "" || status == "" || event == nil {
		return storage.QueuedTurn{}, false, errors.New("postgres session store, session id, execution id, status, and event factory are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("begin queued turn cancellation: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return storage.QueuedTurn{}, false, err
	}

	var item storage.QueuedTurn
	var request []byte
	var createdAt, updatedAt int64
	err = tx.QueryRow(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 AND execution_id = $2
	`, sessionID, executionID).
		Scan(&item.SessionID, &item.QueueID, &item.Position, &item.ExecutionID, &request, &item.Status, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, false, nil
	}
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("load queued turn to cancel: %w", err)
	}
	item.Request = append(json.RawMessage(nil), request...)
	item.CreatedAt = time.Unix(0, createdAt)
	item.UpdatedAt = time.Unix(0, updatedAt)
	if item.Status != storage.QueuedTurnQueued {
		return item, false, nil
	}

	tag, err := tx.Exec(ctx, `
		DELETE FROM queued_turn_inputs
		WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3 AND status = $4
	`, sessionID, item.QueueID, executionID, storage.QueuedTurnQueued)
	if err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("cancel queued turn: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return item, false, nil
	}
	now := time.Now()
	if err := upsertTurnResultTx(ctx, tx, sessionID, executionID, status, nil, now); err != nil {
		return storage.QueuedTurn{}, false, err
	}
	payload := event(item)
	if !json.Valid(payload) {
		return storage.QueuedTurn{}, false, fmt.Errorf("queued turn cancellation event for %q is invalid JSON", executionID)
	}
	if _, err := appendRuntimeEventTx(ctx, tx, sessionID, payload, now); err != nil {
		return storage.QueuedTurn{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.QueuedTurn{}, false, fmt.Errorf("commit queued turn cancellation: %w", err)
	}
	return item, true, nil
}

func (s *Store) ReplaceQueuedTurnAndCancelAfter(ctx context.Context, sessionID, queueID, executionID string, request, updatedEvent json.RawMessage, cancelledStatus string, cancelledEvent func(storage.QueuedTurn) json.RawMessage) (storage.QueuedTurn, []storage.QueuedTurn, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" || queueID == "" || executionID == "" || !json.Valid(request) || !json.Valid(updatedEvent) || cancelledStatus == "" || cancelledEvent == nil {
		return storage.QueuedTurn{}, nil, false, errors.New("postgres session store, turn identity, request, events, and cancelled status are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("begin queued turn replacement: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return storage.QueuedTurn{}, nil, false, err
	}

	var target storage.QueuedTurn
	var oldRequest []byte
	var createdAt, updatedAt int64
	err = tx.QueryRow(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3
	`, sessionID, queueID, executionID).
		Scan(&target.SessionID, &target.QueueID, &target.Position, &target.ExecutionID, &oldRequest, &target.Status, &createdAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.QueuedTurn{}, nil, false, nil
	}
	if err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("load queued turn to replace: %w", err)
	}
	target.Request = append(json.RawMessage(nil), oldRequest...)
	target.CreatedAt = time.Unix(0, createdAt)
	target.UpdatedAt = time.Unix(0, updatedAt)
	if target.Status != storage.QueuedTurnQueued {
		return target, nil, false, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT session_id, queue_id, position, execution_id, request, status, created_at, updated_at
		FROM queued_turn_inputs WHERE session_id = $1 AND status = $2 AND position > $3 ORDER BY position
	`, sessionID, storage.QueuedTurnQueued, target.Position)
	if err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("list queued turns after replacement target: %w", err)
	}
	var later []storage.QueuedTurn
	for rows.Next() {
		var item storage.QueuedTurn
		var queuedRequest []byte
		var queuedCreatedAt, queuedUpdatedAt int64
		if err := rows.Scan(&item.SessionID, &item.QueueID, &item.Position, &item.ExecutionID, &queuedRequest, &item.Status, &queuedCreatedAt, &queuedUpdatedAt); err != nil {
			rows.Close()
			return storage.QueuedTurn{}, nil, false, fmt.Errorf("read queued turn after replacement target: %w", err)
		}
		item.Request = append(json.RawMessage(nil), queuedRequest...)
		item.CreatedAt = time.Unix(0, queuedCreatedAt)
		item.UpdatedAt = time.Unix(0, queuedUpdatedAt)
		later = append(later, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("read queued turns after replacement target: %w", err)
	}

	now := time.Now()
	tag, err := tx.Exec(ctx, `
		UPDATE queued_turn_inputs SET request = $1, updated_at = $2
		WHERE session_id = $3 AND queue_id = $4 AND execution_id = $5 AND status = $6
	`, []byte(request), now.UnixNano(), sessionID, queueID, executionID, storage.QueuedTurnQueued)
	if err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("replace queued turn request: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return target, nil, false, nil
	}
	if _, err := appendRuntimeEventTx(ctx, tx, sessionID, updatedEvent, now); err != nil {
		return storage.QueuedTurn{}, nil, false, err
	}

	cancelled := make([]storage.QueuedTurn, 0, len(later))
	for _, item := range later {
		tag, err := tx.Exec(ctx, `
			DELETE FROM queued_turn_inputs
			WHERE session_id = $1 AND queue_id = $2 AND execution_id = $3 AND status = $4
		`, sessionID, item.QueueID, item.ExecutionID, storage.QueuedTurnQueued)
		if err != nil {
			return storage.QueuedTurn{}, nil, false, fmt.Errorf("cancel queued turn %q after replacement: %w", item.ExecutionID, err)
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		if err := upsertTurnResultTx(ctx, tx, sessionID, item.ExecutionID, cancelledStatus, nil, now); err != nil {
			return storage.QueuedTurn{}, nil, false, err
		}
		payload := cancelledEvent(item)
		if !json.Valid(payload) {
			return storage.QueuedTurn{}, nil, false, fmt.Errorf("queued turn cancellation event for %q is invalid JSON", item.ExecutionID)
		}
		if _, err := appendRuntimeEventTx(ctx, tx, sessionID, payload, now); err != nil {
			return storage.QueuedTurn{}, nil, false, err
		}
		cancelled = append(cancelled, item)
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.QueuedTurn{}, nil, false, fmt.Errorf("commit queued turn replacement: %w", err)
	}
	target.Request = append(json.RawMessage(nil), request...)
	target.UpdatedAt = now
	return target, cancelled, true, nil
}

func (s *Store) ForkPausedTask(ctx context.Context, sourceSessionID, sourceRunID, sourceExecutionID, forkSessionID, forkRunID, forkExecutionID, forkQueueID string, request, event json.RawMessage) error {
	if s == nil || s.pool == nil || ctx == nil || sourceSessionID == "" || sourceRunID == "" || sourceExecutionID == "" ||
		forkSessionID == "" || forkRunID == "" || forkExecutionID == "" || forkQueueID == "" || !json.Valid(request) || !json.Valid(event) {
		return errors.New("session store, source and fork identities, and valid request/event JSON are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin paused task fork: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, forkSessionID); err != nil {
		return err
	}

	now := time.Now().UnixNano()
	rows, err := tx.Query(ctx, `SELECT id, data FROM commands WHERE session_id = $1 AND execution_id = $2 ORDER BY seq`, sourceSessionID, sourceExecutionID)
	if err != nil {
		return fmt.Errorf("load source command records: %w", err)
	}
	type cmdRow struct {
		id   string
		data []byte
	}
	var copiedCmds []cmdRow
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return fmt.Errorf("scan source command record: %w", err)
		}
		var rec storage.CommandRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			rows.Close()
			return fmt.Errorf("decode source command record: %w", err)
		}
		rec.Info.SessionID = forkSessionID
		rec.Info.ExecutionID = forkExecutionID
		rec.Info.TaskID = ""
		rewritten, err := json.Marshal(rec)
		if err != nil {
			rows.Close()
			return fmt.Errorf("encode forked command record: %w", err)
		}
		copiedCmds = append(copiedCmds, cmdRow{id: id, data: rewritten})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate source command records: %w", err)
	}
	for _, cmd := range copiedCmds {
		if _, err := tx.Exec(ctx, `INSERT INTO commands (session_id, id, execution_id, data) VALUES ($1, $2, $3, $4)`,
			forkSessionID, cmd.id, forkExecutionID, cmd.data); err != nil {
			return fmt.Errorf("copy command records: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO tool_invocations (
			run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		)
		SELECT $1, invocation_id, $2, $3, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations
		WHERE session_id = $4 AND run_id = $5 AND execution_id = $6
	`, forkRunID, forkSessionID, forkExecutionID, sourceSessionID, sourceRunID, sourceExecutionID); err != nil {
		return fmt.Errorf("copy forked task tool receipts: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO graph_resume_inputs (
			session_id, run_id, invocation_id, call_id, payload, digest, consumed, created_at
		)
		SELECT $1, $2, invocation_id, call_id, payload, digest, consumed, created_at
		FROM graph_resume_inputs
		WHERE session_id = $3 AND run_id = $4
	`, forkSessionID, forkRunID, sourceSessionID, sourceRunID); err != nil {
		return fmt.Errorf("copy forked task continuation receipts: %w", err)
	}

	var position int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(MAX(position), -1) + 1 FROM queued_turn_inputs WHERE session_id = $1`, forkSessionID).Scan(&position); err != nil {
		return fmt.Errorf("allocate forked paused turn position: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO queued_turn_inputs (session_id, queue_id, position, execution_id, request, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, forkSessionID, forkQueueID, position, forkExecutionID, []byte(request), storage.QueuedTurnPaused, now, now); err != nil {
		return fmt.Errorf("create forked paused turn: %w", err)
	}

	var budgetReason string
	var modelFailure []byte
	err = tx.QueryRow(ctx, `
		SELECT model_failure, budget_reason FROM turn_results WHERE session_id = $1 AND execution_id = $2
	`, sourceSessionID, sourceExecutionID).Scan(&modelFailure, &budgetReason)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read source paused turn result: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO turn_results (session_id, execution_id, status, response, model_failure, budget_reason, updated_at)
		VALUES ($1, $2, $3, NULL, $4, $5, $6)
	`, forkSessionID, forkExecutionID, "paused", modelFailure, budgetReason, now); err != nil {
		return fmt.Errorf("create forked paused turn result: %w", err)
	}
	if _, err := appendRuntimeEventTx(ctx, tx, forkSessionID, event, time.Now()); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit paused task fork: %w", err)
	}
	return nil
}

func upsertTurnResultTx(ctx context.Context, tx pgx.Tx, sessionID, executionID, status string, response json.RawMessage, now time.Time, budgetReasons ...string) error {
	var payload []byte
	if len(response) > 0 {
		payload = []byte(response)
	}
	budgetReason := ""
	if len(budgetReasons) > 0 {
		budgetReason = budgetReasons[0]
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO turn_results (session_id, execution_id, status, response, budget_reason, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (session_id, execution_id) DO UPDATE SET
			model_failure = NULL,
			status = EXCLUDED.status,
			response = EXCLUDED.response,
			budget_reason = EXCLUDED.budget_reason,
			updated_at = EXCLUDED.updated_at
	`, sessionID, executionID, status, payload, budgetReason, now.UnixNano()); err != nil {
		return fmt.Errorf("persist turn result: %w", err)
	}
	return nil
}

func (s *Store) TurnResult(ctx context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	if s == nil || s.pool == nil || sessionID == "" || executionID == "" {
		return storage.TurnResult{}, false, errors.New("postgres session store, session id, and execution id are required")
	}
	var result storage.TurnResult
	var response, modelFailure []byte
	var updatedAt int64
	err := s.pool.QueryRow(ctx, `
		SELECT model_failure, session_id, execution_id, status, response, budget_reason, updated_at
		FROM turn_results WHERE session_id = $1 AND execution_id = $2
	`, sessionID, executionID).
		Scan(&modelFailure, &result.SessionID, &result.ExecutionID, &result.Status, &response, &result.BudgetReason, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.TurnResult{}, false, nil
	}
	if err != nil {
		return storage.TurnResult{}, false, fmt.Errorf("load turn result: %w", err)
	}
	result.ModelFailure = append(json.RawMessage(nil), modelFailure...)
	result.Response = append(json.RawMessage(nil), response...)
	result.UpdatedAt = time.Unix(0, updatedAt)
	return result, true, nil
}
