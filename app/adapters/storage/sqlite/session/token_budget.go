package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

type TokenReservation = storage.TokenReservation

// SetExecutionTokenBudget creates or updates the absolute limit without
// changing reservations already recorded for this execution.
func (s *Store) SetExecutionTokenBudget(ctx context.Context, sessionID, executionID string, limit int64) error {
	if s == nil || s.db == nil {
		return errors.New("session store is not open")
	}
	if sessionID == "" || executionID == "" || limit < 0 {
		return errors.New("session id, execution id, and a non-negative token limit are required")
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO execution_token_budgets(execution_id, session_id, token_limit, updated_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(execution_id) DO UPDATE SET token_limit=excluded.token_limit, updated_at=excluded.updated_at WHERE session_id=excluded.session_id`,
		executionID, sessionID, limit, time.Now().UnixNano())
	if err != nil {
		return fmt.Errorf("save execution token budget: %w", err)
	}
	return checkChanged(res, nil)
}

// ReserveExecutionTokens atomically reserves input plus output capacity. The
// bool result is false when the request cannot fit under the current limit.
func (s *Store) ReserveExecutionTokens(ctx context.Context, executionID string, inputEstimate, requestedOutput int64) (TokenReservation, bool, error) {
	if s == nil || s.db == nil {
		return TokenReservation{}, false, errors.New("session store is not open")
	}
	if executionID == "" || inputEstimate < 0 || requestedOutput < 0 {
		return TokenReservation{}, false, errors.New("execution id and non-negative token estimates are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TokenReservation{}, false, fmt.Errorf("begin token reservation: %w", err)
	}
	defer tx.Rollback()
	var limit int64
	if err := tx.QueryRowContext(ctx, `SELECT token_limit FROM execution_token_budgets WHERE execution_id = ?`, executionID).Scan(&limit); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TokenReservation{}, false, storage.ErrNotFound
		}
		return TokenReservation{}, false, fmt.Errorf("load execution token budget: %w", err)
	}
	var spent, reserved int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(coalesce(actual_tokens, 0)), 0),
		coalesce(sum(CASE WHEN actual_tokens IS NULL THEN reserved_tokens ELSE 0 END), 0)
		FROM execution_token_reservations WHERE execution_id = ?`, executionID).Scan(&spent, &reserved); err != nil {
		return TokenReservation{}, false, fmt.Errorf("read execution token reservations: %w", err)
	}
	outputLimit := requestedOutput
	outputWasLimited := false
	if limit > 0 {
		available := limit - spent - reserved
		if inputEstimate >= available {
			return TokenReservation{}, false, nil
		}
		available -= inputEstimate
		if outputLimit <= 0 || outputLimit > available {
			outputLimit = available
			outputWasLimited = requestedOutput <= 0 || outputLimit < requestedOutput
		}
		if outputLimit <= 0 {
			return TokenReservation{}, false, nil
		}
	}
	reservedTokens := inputEstimate + outputLimit
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_token_reservations(execution_id, reserved_tokens, created_at) VALUES(?, ?, ?)`,
		executionID, reservedTokens, time.Now().UnixNano()); err != nil {
		return TokenReservation{}, false, fmt.Errorf("save execution token reservation: %w", err)
	}
	var reservationID int64
	if err := tx.QueryRowContext(ctx, `SELECT last_insert_rowid()`).Scan(&reservationID); err != nil {
		return TokenReservation{}, false, fmt.Errorf("read token reservation id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TokenReservation{}, false, fmt.Errorf("commit token reservation: %w", err)
	}
	return TokenReservation{ID: reservationID, OutputLimit: outputLimit, OutputWasLimited: outputWasLimited}, true, nil
}

func (s *Store) ExecutionRequestCount(ctx context.Context, executionID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM execution_token_reservations WHERE execution_id=?`, executionID).Scan(&count)
	return count, err
}

func (s *Store) FinishManualCompaction(ctx context.Context, id, execution string, version int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM session_documents WHERE session_id=? AND namespace=? AND doc_key=? AND version=? AND json_extract(data,'$.execution_id')=?`, id, storage.CompactionNamespace, storage.PendingCompaction, version, execution)
	if err = checkChanged(res, err); err != nil {
		return err
	}
	if err = releaseBudgetTx(ctx, tx, id, execution); err != nil {
		return err
	}
	return tx.Commit()
}
