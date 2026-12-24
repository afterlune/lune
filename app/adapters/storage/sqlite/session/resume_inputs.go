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
	return s.putResumeInput(ctx, expected.SessionID, "", "", input, &expected, nil)
}

func (s *Store) AdmitToolApproval(ctx context.Context, sessionID, workspace, executionID string, input ResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	if workspace == "" || executionID == "" {
		return false, errors.New("workspace and execution id are required for tool approval")
	}
	return s.putResumeInput(ctx, sessionID, workspace, executionID, input, nil, mutate)
}

func (s *Store) putResumeInput(ctx context.Context, sessionID, workspace, executionID string, input ResumeInput, expected *storage.CheckpointRef, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	if s == nil || s.db == nil || ctx == nil || sessionID == "" || input.RunID == "" || input.InvocationID == "" || input.CallID == "" || len(input.Payload) == 0 {
		return false, errors.New("session store, context, wait identity, and payload are required")
	}
	digest := sha256.Sum256(input.Payload)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin resume input: %w", err)
	}
	defer tx.Rollback()
	if expected != nil {
		if err := checkLiveCheckpoint(ctx, tx, *expected); err != nil {
			return false, err
		}
	}
	var storedDigest []byte
	err = tx.QueryRowContext(ctx, `SELECT digest FROM resume_inputs
		WHERE session_id = ? AND run_id = ? AND invocation_id = ? AND call_id = ?`,
		sessionID, input.RunID, input.InvocationID, input.CallID).Scan(&storedDigest)
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return false, errors.New("a different answer is already recorded for this wait")
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit resume input check: %w", err)
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("inspect resume input: %w", err)
	}
	if executionID != "" {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM queued_turn_inputs WHERE session_id = ? AND execution_id = ? AND (status IN (?, ?) OR (status = ? AND json_extract(CAST(request AS TEXT), '$.resume') = 1)))`,
			sessionID, executionID, QueuedTurnActive, QueuedTurnPaused, QueuedTurnQueued).Scan(&pending); err != nil {
			return false, err
		}
		if !pending {
			return false, errors.New("approval execution is no longer pending in this session")
		}
		if mutate != nil {
			if err := modifyFieldsTx(ctx, tx, sessionID, workspace, approvalGrantFields, mutate); err != nil {
				return false, err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO resume_inputs
		(session_id, run_id, invocation_id, call_id, payload, digest, consumed, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, ?)`, sessionID, input.RunID, input.InvocationID, input.CallID, input.Payload, digest[:], time.Now().UnixNano())
	if err != nil {
		return false, fmt.Errorf("save resume input: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit resume input: %w", err)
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
