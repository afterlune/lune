package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type ResumeInput = storage.ResumeInput

// PutResumeInput stores one answer before its continuation runs.
// Identical retries are idempotent; a different payload for the same wait is rejected.
func (s *Store) PutResumeInput(ctx context.Context, expected storage.CheckpointRef, input ResumeInput) (bool, error) {
	if !expected.Valid() || expected.RunID != input.RunID {
		return false, storage.ErrCheckpointConflict
	}
	if input.InvocationID == "" || input.CallID == "" || len(input.Payload) == 0 {
		return false, errors.New("missing wait identity or payload")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err = checkLiveCheckpoint(ctx, tx, expected); err != nil {
		return false, err
	}
	inserted, err := putResumeInputTx(ctx, tx, expected.SessionID, input)
	if err != nil {
		return false, err
	}
	return inserted, tx.Commit()
}

func putResumeInputTx(ctx context.Context, tx *sql.Tx, sessionID string, input ResumeInput) (bool, error) {
	digest := sha256.Sum256(input.Payload)
	var storedDigest []byte
	err := tx.QueryRowContext(ctx, `SELECT digest FROM resume_inputs
		WHERE session_id = ? AND run_id = ? AND invocation_id = ? AND call_id = ?`,
		sessionID, input.RunID, input.InvocationID, input.CallID).Scan(&storedDigest)
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return false, errors.New("a different answer is already recorded for this wait")
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("inspect resume input: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO resume_inputs
		(session_id, run_id, invocation_id, call_id, payload, digest, consumed, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?)`, sessionID, input.RunID, input.InvocationID, input.CallID, input.Payload, digest[:], time.Now().UnixNano())
	if err != nil {
		return false, fmt.Errorf("save resume input: %w", err)
	}
	return true, nil
}

// ResumeInputs returns inputs not yet confirmed by the execution checkpoint.
func (s *Store) ResumeInputs(ctx context.Context, sessionID, runID string) ([]ResumeInput, error) {
	if s == nil || s.db == nil || ctx == nil || sessionID == "" || runID == "" {
		return nil, errors.New("session store, context, session id, and run id are required")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT invocation_id, call_id, payload FROM resume_inputs
		WHERE session_id = ? AND run_id = ? AND consumed = 0 ORDER BY created_at, invocation_id, call_id`, sessionID, runID)
	if err != nil {
		return nil, fmt.Errorf("load resume inputs: %w", err)
	}
	defer rows.Close()
	var inputs []ResumeInput
	for rows.Next() {
		var input ResumeInput
		input.SessionID = sessionID
		input.RunID = runID
		if err := rows.Scan(&input.InvocationID, &input.CallID, &input.Payload); err != nil {
			return nil, fmt.Errorf("scan resume input: %w", err)
		}
		inputs = append(inputs, input)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read resume inputs: %w", err)
	}
	return inputs, nil
}

func (s *Store) DeleteResumeInput(ctx context.Context, sessionID string, input ResumeInput) error {
	if s == nil || s.db == nil || ctx == nil || sessionID == "" || input.RunID == "" || input.InvocationID == "" || input.CallID == "" {
		return errors.New("session store, context, and wait identity are required")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM resume_inputs
		WHERE session_id = ? AND run_id = ? AND invocation_id = ? AND call_id = ?`, sessionID, input.RunID, input.InvocationID, input.CallID); err != nil {
		return fmt.Errorf("delete resume input: %w", err)
	}
	return nil
}

func (s *Store) DeleteResumeInputs(ctx context.Context, sessionID, runID string) error {
	if s == nil || s.db == nil || ctx == nil || sessionID == "" || runID == "" {
		return errors.New("session store, context, session id, and run id are required")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM resume_inputs WHERE session_id = ? AND run_id = ?`, sessionID, runID); err != nil {
		return fmt.Errorf("delete resume inputs: %w", err)
	}
	return nil
}

// HasResumeInput also sees consumed receipts, preventing late draft writes.
func (s *Store) HasResumeInput(ctx context.Context, sessionID, runID, invocationID, callID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resume_inputs WHERE session_id=? AND run_id=? AND invocation_id=? AND call_id=?)`, sessionID, runID, invocationID, callID).Scan(&exists)
	return exists, err
}

func (s *Store) AdmitResume(ctx context.Context, a storage.ResumeAdmission) (QueuedTurn, error) {
	var zero QueuedTurn
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	ref, q := a.Expected, a.Turn
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT c.payload FROM execution_checkpoints c JOIN sessions s ON s.id=? AND s.workspace=?
 WHERE c.run_id=? AND c.execution_id=? AND c.revision=?
 AND NOT EXISTS(SELECT 1 FROM turn_results r WHERE r.session_id=s.id AND r.execution_id=c.execution_id AND r.status<>'paused')`,
		ref.SessionID, a.Workspace, ref.RunID, ref.ExecutionID, ref.Revision).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, storage.ErrCheckpointConflict
	}
	if err != nil {
		return zero, err
	}
	old := &QueuedTurn{SessionID: ref.SessionID, ExecutionID: ref.ExecutionID}
	err = tx.QueryRowContext(ctx, "SELECT queue_id,position,status,request FROM queued_turn_inputs WHERE session_id=? AND execution_id=?", ref.SessionID, ref.ExecutionID).Scan(&old.QueueID, &old.Position, &old.Status, &old.Request)
	if errors.Is(err, sql.ErrNoRows) {
		old = nil
	} else if err != nil {
		return zero, err
	}
	if err = a.Validate(payload, old); err != nil {
		return zero, err
	}
	if r := a.Reply; r != nil {
		inserted, err := putResumeInputTx(ctx, tx, ref.SessionID, *r)
		if err != nil {
			return zero, err
		}
		if !inserted {
			return zero, storage.ErrSubmissionConflict
		}
		if a.Grant != nil {
			if err = modifyFieldsTx(ctx, tx, ref.SessionID, a.Workspace, approvalGrantFields, a.Grant); err != nil {
				return zero, err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM turn_results WHERE session_id=? AND execution_id=? AND status='paused'", q.SessionID, q.ExecutionID); err != nil {
		return zero, err
	}
	now := time.Now()
	if old == nil {
		q.Position = -1
		_, err = enqueueTurnTx(ctx, tx, &q, a.Event, now)
	} else {
		q.Position = old.Position
		err = checkChanged(tx.ExecContext(ctx, `UPDATE queued_turn_inputs SET status=?,request=?,updated_at=? WHERE session_id=? AND queue_id=? AND execution_id=?`, q.Status, []byte(q.Request), now.UnixNano(), q.SessionID, q.QueueID, q.ExecutionID))
		if err == nil {
			_, err = appendRuntimeEventTx(ctx, tx, q.SessionID, a.Event, now)
		}
	}
	if err != nil {
		return zero, err
	}
	return q, tx.Commit()
}

func (s *Store) AmendPausedTurn(ctx context.Context, expected QueuedTurn, request json.RawMessage, d storage.DocumentMutation) error {
	if expected.Status != storage.QueuedTurnPaused || !json.Valid(request) || d.Mutate == nil || d.Namespace == "" || d.Key == "" {
		return storage.ErrCheckpointConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = checkChanged(tx.ExecContext(ctx, `UPDATE queued_turn_inputs SET request=?,updated_at=?
 WHERE session_id=? AND queue_id=? AND execution_id=? AND status='paused' AND request=? AND updated_at=?`,
		[]byte(request), time.Now().UnixNano(), expected.SessionID, expected.QueueID, expected.ExecutionID, []byte(expected.Request), expected.UpdatedAt.UnixNano()))
	if err != nil {
		return err
	}
	if _, _, err := mutateDocumentTx(ctx, tx, expected.SessionID, d.Namespace, d.Key, "", d.Mutate, d.Event); err != nil {
		return err
	}
	return tx.Commit()
}
