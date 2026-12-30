package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type TurnResult = storage.TurnResult

func upsertTurnResultTx(ctx context.Context, tx *sql.Tx, result TurnResult) error {
	sessionID, executionID := result.SessionID, result.ExecutionID
	var payload, failure any
	if len(result.Response) > 0 {
		payload = []byte(result.Response)
	}
	if len(result.ModelFailure) > 0 {
		failure = []byte(result.ModelFailure)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turn_results(session_id, execution_id, status, response, model_failure, budget_reason, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, execution_id) DO UPDATE SET model_failure = excluded.model_failure, status = excluded.status, response = excluded.response, budget_reason = excluded.budget_reason,
		updated_at = excluded.updated_at`,
		sessionID, executionID, result.Status, payload, failure, result.BudgetReason, result.UpdatedAt.UnixNano()); err != nil {
		return fmt.Errorf("persist turn result: %w", err)
	}
	if !storage.IsTerminal(result.Status) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_log(session_id,execution_id,status,created_at) VALUES(?,?,?,?)`,
		sessionID, executionID, result.Status, result.UpdatedAt.UnixNano()); err != nil {
		return fmt.Errorf("record terminal execution: %w", err)
	}
	if err := finishTaskChanges(ctx, tx, sessionID, executionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tool_invocations WHERE session_id=? AND execution_id=?", sessionID, executionID); err != nil {
		return fmt.Errorf("release tool invocations: %w", err)
	}
	return releaseBudgetTx(ctx, tx, sessionID, executionID)
}

func releaseBudgetTx(ctx context.Context, tx *sql.Tx, sessionID, executionID string) error {
	// A child may use the root's budget. Only the owning execution can release it.
	if _, err := tx.ExecContext(ctx, "DELETE FROM execution_token_reservations WHERE execution_id IN (SELECT execution_id FROM execution_token_budgets WHERE session_id=? AND execution_id=?)", sessionID, executionID); err != nil {
		return fmt.Errorf("release token reservations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM execution_token_budgets WHERE session_id=? AND execution_id=?", sessionID, executionID); err != nil {
		return fmt.Errorf("release token budget: %w", err)
	}
	return nil
}

func (s *Store) TurnResult(ctx context.Context, sessionID, executionID string) (TurnResult, bool, error) {
	if s == nil || s.db == nil || sessionID == "" || executionID == "" {
		return TurnResult{}, false, errors.New("session store, session id, and execution id are required")
	}
	return readTurnResult(ctx, s.db, sessionID, executionID)
}

func readTurnResult(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, sessionID, executionID string) (TurnResult, bool, error) {
	var result TurnResult
	var response []byte
	var modelFailure []byte
	var updatedAt int64
	err := q.QueryRowContext(ctx, `SELECT model_failure, session_id, execution_id, status, response, budget_reason, updated_at
		FROM turn_results WHERE session_id = ? AND execution_id = ?`, sessionID, executionID).
		Scan(&modelFailure, &result.SessionID, &result.ExecutionID, &result.Status, &response, &result.BudgetReason, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TurnResult{}, false, nil
	}
	if err != nil {
		return TurnResult{}, false, fmt.Errorf("load turn result: %w", err)
	}
	result.ModelFailure = append(json.RawMessage(nil), modelFailure...)
	result.Response = append(json.RawMessage(nil), response...)
	result.UpdatedAt = time.Unix(0, updatedAt)
	return result, true, nil
}
