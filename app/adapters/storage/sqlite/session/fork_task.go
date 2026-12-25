package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (s *Store) ForkPausedTask(ctx context.Context, f storage.PausedFork) error {
	if err := f.Validate(); err != nil {
		return err
	}
	sourceSessionID, sourceRunID, sourceExecutionID := f.Source.SessionID, f.Source.RunID, f.Source.ExecutionID
	forkSessionID, forkRunID, forkExecutionID := f.Session.ID, f.Checkpoint.RunID, f.Checkpoint.ExecutionID
	forkQueueID, externalWaitID, request, event := f.QueueID, f.ExternalWaitID, f.Request, f.Event
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin paused task fork: %w", err)
	}
	defer tx.Rollback()
	if err := checkLiveCheckpoint(ctx, tx, f.Source); err != nil {
		return err
	}
	var paused bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM queued_turn_inputs WHERE session_id=? AND execution_id=? AND status=?)`, sourceSessionID, sourceExecutionID, QueuedTurnPaused).Scan(&paused); err != nil {
		return err
	}
	if !paused {
		return storage.ErrCheckpointConflict
	}
	if err := insertSession(ctx, tx, f.Session); err != nil {
		return err
	}
	if err := insertCheckpoint(ctx, tx, f.Checkpoint); err != nil {
		return err
	}
	now := time.Now().UnixNano()
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_token_budgets(execution_id,session_id,token_limit,updated_at) VALUES(?,?,?,?)`, forkExecutionID, forkSessionID, f.TokenBudget, now); err != nil {
		return fmt.Errorf("initialize fork budget: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tool_invocations(
		run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
	) SELECT ?, invocation_id, ?, ?, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations WHERE session_id = ? AND run_id = ? AND execution_id = ?`,
		forkRunID, forkSessionID, forkExecutionID, sourceSessionID, sourceRunID, sourceExecutionID); err != nil {
		return fmt.Errorf("copy forked task tool receipts: %w", err)
	}
	if externalWaitID != "" {
		copied, err := tx.ExecContext(ctx, `INSERT INTO resume_inputs(
 session_id, run_id, invocation_id, call_id, payload, digest, consumed, created_at
 ) SELECT ?, ?, invocation_id, call_id, payload, digest, consumed, created_at
 FROM resume_inputs WHERE session_id=? AND run_id=? AND invocation_id=? AND call_id=? AND consumed=0`,
			forkSessionID, forkRunID, sourceSessionID, sourceRunID, f.ExternalWaitOwner, externalWaitID)
		if err != nil {
			return fmt.Errorf("copy external reply: %w", err)
		}
		n, err := copied.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			turn := f.AnsweredTurn()
			if _, err = enqueueTurnTx(ctx, tx, &turn, f.AnsweredEvent, time.Now()); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO queued_turn_inputs(
		session_id, queue_id, position, execution_id, request, status, created_at, updated_at
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, forkSessionID, forkQueueID, 0, forkExecutionID, []byte(request), QueuedTurnPaused, now, now); err != nil {
		return fmt.Errorf("create forked paused turn: %w", err)
	}
	var budgetReason string
	var modelFailure []byte
	err = tx.QueryRowContext(ctx, `SELECT model_failure, budget_reason FROM turn_results WHERE session_id = ? AND execution_id = ?`, sourceSessionID, sourceExecutionID).Scan(&modelFailure, &budgetReason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read source paused turn result: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO turn_results(session_id, execution_id, status, response, model_failure, budget_reason, updated_at)
		VALUES(?, ?, ?, NULL, ?, ?, ?)`, forkSessionID, forkExecutionID, "paused", modelFailure, budgetReason, now); err != nil {
		return fmt.Errorf("create forked paused turn result: %w", err)
	}
	if _, err := appendRuntimeEventTx(ctx, tx, forkSessionID, event, time.Now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit paused task fork: %w", err)
	}
	return nil
}
