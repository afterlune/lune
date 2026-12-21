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

func (s *Store) AppendRuntimeEvent(ctx context.Context, sessionID string, payload json.RawMessage) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" || !json.Valid(payload) {
		return 0, errors.New("postgres session store, session id, and valid event JSON are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin runtime event append: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	cursor, err := appendRuntimeEventTx(ctx, tx, sessionID, payload, time.Now())
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit runtime event: %w", err)
	}
	return cursor, nil
}

func appendRuntimeEventTx(ctx context.Context, tx pgx.Tx, sessionID string, payload json.RawMessage, createdAt time.Time) (int64, error) {
	var cursor int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO runtime_events (session_id, payload, created_at)
		VALUES ($1, $2, $3) RETURNING id
	`, sessionID, []byte(payload), createdAt.UnixNano()).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("append runtime event: %w", err)
	}
	return cursor, nil
}

func (s *Store) RuntimeEventsAfter(ctx context.Context, sessionID string, cursor int64, limit int) ([]storage.RuntimeEvent, error) {
	if s == nil || s.pool == nil || sessionID == "" {
		return nil, errors.New("postgres session store and session id are required")
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, session_id, payload, created_at FROM runtime_events
		WHERE session_id = $1 AND id > $2 ORDER BY id LIMIT $3
	`, sessionID, cursor, limit)
	if err != nil {
		return nil, fmt.Errorf("read runtime events: %w", err)
	}
	defer rows.Close()

	capacity := limit
	if capacity > 128 {
		capacity = 128
	}
	events := make([]storage.RuntimeEvent, 0, capacity)
	for rows.Next() {
		var event storage.RuntimeEvent
		var payload []byte
		var createdAt int64
		if err := rows.Scan(&event.Cursor, &event.SessionID, &payload, &createdAt); err != nil {
			return nil, fmt.Errorf("read runtime event: %w", err)
		}
		event.Payload = append(json.RawMessage(nil), payload...)
		event.CreatedAt = time.Unix(0, createdAt)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read runtime events: %w", err)
	}
	return events, nil
}

func (s *Store) LatestRuntimeEventCursor(ctx context.Context, sessionID string) (int64, error) {
	if s == nil || s.pool == nil || sessionID == "" {
		return 0, errors.New("postgres session store and session id are required")
	}
	var cursor int64
	if err := s.pool.QueryRow(ctx, `SELECT coalesce(MAX(id), 0) FROM runtime_events WHERE session_id = $1`, sessionID).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("read latest runtime event cursor: %w", err)
	}
	return cursor, nil
}

func (s *Store) PutGraphResumeInput(ctx context.Context, sessionID string, input storage.GraphResumeInput) (bool, error) {
	return s.putGraphResumeInput(ctx, sessionID, "", "", input, nil)
}

func (s *Store) AdmitToolApproval(ctx context.Context, sessionID, workspace, executionID string, input storage.GraphResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	if workspace == "" || executionID == "" {
		return false, errors.New("workspace and execution id are required for tool approval")
	}
	return s.putGraphResumeInput(ctx, sessionID, workspace, executionID, input, mutate)
}

func (s *Store) putGraphResumeInput(ctx context.Context, sessionID, workspace, executionID string, input storage.GraphResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	if s == nil || s.pool == nil || ctx == nil || sessionID == "" || input.RunID == "" || input.InvocationID == "" || input.CallID == "" || len(input.Payload) == 0 {
		return false, errors.New("session store, context, wait identity, and payload are required")
	}
	digest := sha256.Sum256(input.Payload)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin graph resume input: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := advisoryLockSessionTx(ctx, tx, sessionID); err != nil {
		return false, err
	}
	if executionID != "" {
		if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
			return false, err
		}
	}
	var storedDigest []byte
	err = tx.QueryRow(ctx, `
		SELECT digest FROM graph_resume_inputs
		WHERE session_id = $1 AND run_id = $2 AND invocation_id = $3 AND call_id = $4
	`, sessionID, input.RunID, input.InvocationID, input.CallID).Scan(&storedDigest)
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return false, errors.New("a different answer is already recorded for this wait")
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit graph resume input check: %w", err)
		}
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("inspect graph resume input: %w", err)
	}
	if executionID != "" {
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM queued_turn_inputs WHERE session_id = $1 AND execution_id = $2 AND (status IN ($3, $4) OR (status = $5 AND convert_from(request, 'UTF8')::jsonb -> 'resume' = 'true'::jsonb)))`,
			sessionID, executionID, storage.QueuedTurnActive, storage.QueuedTurnPaused, storage.QueuedTurnQueued).Scan(&pending); err != nil {
			return false, err
		}
		if !pending {
			return false, errors.New("approval execution is no longer pending in this session")
		}
		if mutate != nil {
			if err := modifyFieldsTx(ctx, tx, sessionID, workspace, []string{"approvals", "path_grants"}, mutate); err != nil {
				return false, err
			}
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO graph_resume_inputs (session_id, run_id, invocation_id, call_id, payload, digest, consumed, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, 0, $7)
	`, sessionID, input.RunID, input.InvocationID, input.CallID, input.Payload, digest[:], time.Now().UnixNano()); err != nil {
		return false, fmt.Errorf("save graph resume input: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit graph resume input: %w", err)
	}
	return true, nil
}

func (s *Store) GraphResumeInputs(ctx context.Context, sessionID, runID string) ([]storage.GraphResumeInput, error) {
	if s == nil || s.pool == nil || ctx == nil || sessionID == "" || runID == "" {
		return nil, errors.New("session store, context, session id, and run id are required")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT invocation_id, call_id, payload FROM graph_resume_inputs
		WHERE session_id = $1 AND run_id = $2 AND consumed = 0 ORDER BY created_at, invocation_id, call_id
	`, sessionID, runID)
	if err != nil {
		return nil, fmt.Errorf("load graph resume inputs: %w", err)
	}
	defer rows.Close()

	var inputs []storage.GraphResumeInput
	for rows.Next() {
		var input storage.GraphResumeInput
		input.RunID = runID
		if err := rows.Scan(&input.InvocationID, &input.CallID, &input.Payload); err != nil {
			return nil, fmt.Errorf("scan graph resume input: %w", err)
		}
		inputs = append(inputs, input)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read graph resume inputs: %w", err)
	}
	return inputs, nil
}

func (s *Store) MarkGraphResumeInputConsumed(ctx context.Context, sessionID string, input storage.GraphResumeInput) error {
	if s == nil || s.pool == nil || ctx == nil || sessionID == "" || input.RunID == "" || input.InvocationID == "" || input.CallID == "" {
		return errors.New("session store, context, and wait identity are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE graph_resume_inputs SET consumed = 1, payload = ''::bytea
		WHERE session_id = $1 AND run_id = $2 AND invocation_id = $3 AND call_id = $4
	`, sessionID, input.RunID, input.InvocationID, input.CallID); err != nil {
		return fmt.Errorf("mark graph resume input consumed: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) DeleteGraphResumeInput(ctx context.Context, sessionID string, input storage.GraphResumeInput) error {
	if s == nil || s.pool == nil || ctx == nil || sessionID == "" || input.RunID == "" || input.InvocationID == "" || input.CallID == "" {
		return errors.New("session store, context, and wait identity are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM graph_resume_inputs
		WHERE session_id = $1 AND run_id = $2 AND invocation_id = $3 AND call_id = $4
	`, sessionID, input.RunID, input.InvocationID, input.CallID); err != nil {
		return fmt.Errorf("delete graph resume input: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) DeleteGraphResumeInputs(ctx context.Context, sessionID, runID string) error {
	if s == nil || s.pool == nil || ctx == nil || sessionID == "" || runID == "" {
		return errors.New("session store, context, session id, and run id are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM graph_resume_inputs WHERE session_id = $1 AND run_id = $2`, sessionID, runID); err != nil {
		return fmt.Errorf("delete graph resume inputs: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) HasGraphResumeInput(ctx context.Context, sessionID, runID, invocationID, callID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM graph_resume_inputs
			WHERE session_id = $1 AND run_id = $2 AND invocation_id = $3 AND call_id = $4
		)
	`, sessionID, runID, invocationID, callID).Scan(&exists)
	return exists, err
}

func (s *Store) SetExecutionTokenBudget(ctx context.Context, sessionID, executionID string, limit int64) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if sessionID == "" || executionID == "" || limit < 0 {
		return errors.New("session id, execution id, and a non-negative token limit are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO execution_token_budgets (execution_id, session_id, token_limit, updated_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (execution_id) DO UPDATE SET
			session_id = EXCLUDED.session_id,
			token_limit = EXCLUDED.token_limit,
			updated_at = EXCLUDED.updated_at
	`, executionID, sessionID, limit, time.Now().UnixNano()); err != nil {
		return fmt.Errorf("save execution token budget: %w", err)
	}
	return tx.Commit(ctx)
}

// checkExecutionFenceTx looks up the session for writes addressed by execution ID.
func checkExecutionFenceTx(ctx context.Context, tx pgx.Tx, executionID string) error {
	var sessionID string
	if err := tx.QueryRow(ctx, `SELECT session_id FROM execution_token_budgets WHERE execution_id = $1`, executionID).Scan(&sessionID); err != nil {
		return err
	}
	return checkLeaseFenceTx(ctx, tx, sessionID)
}

func (s *Store) ReserveExecutionTokens(ctx context.Context, executionID string, inputEstimate, requestedOutput int64) (storage.TokenReservation, bool, error) {
	if s == nil || s.pool == nil {
		return storage.TokenReservation{}, false, errors.New("postgres session store is not open")
	}
	if executionID == "" || inputEstimate < 0 || requestedOutput < 0 {
		return storage.TokenReservation{}, false, errors.New("execution id and non-negative token estimates are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.TokenReservation{}, false, fmt.Errorf("begin token reservation: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := checkExecutionFenceTx(ctx, tx, executionID); err != nil {
		return storage.TokenReservation{}, false, err
	}

	var limit int64
	if err := tx.QueryRow(ctx, `
		SELECT token_limit FROM execution_token_budgets WHERE execution_id = $1 FOR UPDATE
	`, executionID).Scan(&limit); err != nil {
		return storage.TokenReservation{}, false, fmt.Errorf("load execution token budget: %w", err)
	}
	var spent, reserved int64
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(sum(coalesce(actual_tokens, 0)), 0),
			coalesce(sum(CASE WHEN actual_tokens IS NULL THEN reserved_tokens ELSE 0 END), 0)
		FROM execution_token_reservations WHERE execution_id = $1
	`, executionID).Scan(&spent, &reserved); err != nil {
		return storage.TokenReservation{}, false, fmt.Errorf("read execution token reservations: %w", err)
	}
	outputLimit := requestedOutput
	outputWasLimited := false
	if limit > 0 {
		available := limit - spent - reserved
		if inputEstimate >= available {
			return storage.TokenReservation{}, false, nil
		}
		available -= inputEstimate
		if outputLimit <= 0 || outputLimit > available {
			outputLimit = available
			outputWasLimited = requestedOutput <= 0 || outputLimit < requestedOutput
		}
		if outputLimit <= 0 {
			return storage.TokenReservation{}, false, nil
		}
	}
	reservedTokens := inputEstimate + outputLimit
	var reservationID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO execution_token_reservations (execution_id, reserved_tokens, created_at)
		VALUES ($1, $2, $3) RETURNING id
	`, executionID, reservedTokens, time.Now().UnixNano()).Scan(&reservationID); err != nil {
		return storage.TokenReservation{}, false, fmt.Errorf("save execution token reservation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.TokenReservation{}, false, fmt.Errorf("commit token reservation: %w", err)
	}
	return storage.TokenReservation{ID: reservationID, OutputLimit: outputLimit, OutputWasLimited: outputWasLimited}, true, nil
}

func (s *Store) SettleExecutionTokens(ctx context.Context, executionID string, reservationID, actualTokens int64) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	if executionID == "" || reservationID <= 0 || actualTokens < 0 {
		return errors.New("execution id, reservation id, and non-negative actual usage are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkExecutionFenceTx(ctx, tx, executionID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE execution_token_reservations SET actual_tokens = $1
		WHERE id = $2 AND execution_id = $3 AND actual_tokens IS NULL
	`, actualTokens, reservationID, executionID)
	if err != nil {
		return fmt.Errorf("settle execution token reservation: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return tx.Commit(ctx)
	}
	var existing *int64
	if err := tx.QueryRow(ctx, `
		SELECT actual_tokens FROM execution_token_reservations WHERE id = $1 AND execution_id = $2
	`, reservationID, executionID).Scan(&existing); err != nil {
		return fmt.Errorf("read settled token reservation: %w", err)
	}
	if existing != nil && *existing == actualTokens {
		return tx.Commit(ctx)
	}
	return errors.New("token reservation was already settled with a different usage value")
}

func (s *Store) DeleteExecutionTokenBudget(ctx context.Context, executionID string) error {
	if s == nil || s.pool == nil {
		return errors.New("postgres session store is not open")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkExecutionFenceTx(ctx, tx, executionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM execution_token_reservations WHERE execution_id = $1`, executionID); err != nil {
		return fmt.Errorf("delete execution token reservations: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM execution_token_budgets WHERE execution_id = $1`, executionID); err != nil {
		return fmt.Errorf("delete execution token budget: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit execution token budget cleanup: %w", err)
	}
	return nil
}

func (s *Store) StartToolInvocation(ctx context.Context, invocation storage.ToolInvocation) (storage.ToolInvocation, bool, error) {
	if s == nil || s.pool == nil {
		return storage.ToolInvocation{}, false, errors.New("postgres session store is not open")
	}
	if invocation.RunID == "" || invocation.InvocationID == "" || invocation.SessionID == "" || invocation.ExecutionID == "" || invocation.CallID == "" || invocation.Name == "" || !json.Valid(invocation.Arguments) {
		return storage.ToolInvocation{}, false, errors.New("tool invocation identity, name, and valid arguments are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return storage.ToolInvocation{}, false, fmt.Errorf("begin tool invocation start: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, invocation.SessionID); err != nil {
		return storage.ToolInvocation{}, false, err
	}
	now := time.Now()
	tag, err := tx.Exec(ctx, `
		INSERT INTO tool_invocations (
			run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULL, $10)
		ON CONFLICT (run_id, invocation_id) DO NOTHING
	`, invocation.RunID, invocation.InvocationID, invocation.SessionID,
		invocation.ExecutionID, invocation.AgentID, invocation.CallID, invocation.Name,
		[]byte(invocation.Arguments), storage.ToolInvocationRunning, now.UnixNano())
	if err != nil {
		return storage.ToolInvocation{}, false, fmt.Errorf("record tool invocation: %w", err)
	}
	created := tag.RowsAffected() > 0

	stored, err := scanToolInvocation(tx.QueryRow(ctx, `
		SELECT run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations WHERE run_id = $1 AND invocation_id = $2
	`, invocation.RunID, invocation.InvocationID))
	if err != nil {
		return storage.ToolInvocation{}, false, err
	}
	if !created && (stored.SessionID != invocation.SessionID || stored.ExecutionID != invocation.ExecutionID || stored.AgentID != invocation.AgentID || stored.CallID != invocation.CallID || stored.Name != invocation.Name || !bytes.Equal(stored.Arguments, invocation.Arguments)) {
		return storage.ToolInvocation{}, false, errors.New("tool invocation ID conflicts with a previously recorded operation")
	}
	if err := tx.Commit(ctx); err != nil {
		return storage.ToolInvocation{}, false, err
	}
	return stored, created, nil
}

func scanToolInvocation(row pgx.Row) (storage.ToolInvocation, error) {
	var invocation storage.ToolInvocation
	var arguments, output []byte
	var updatedAt int64
	if err := row.Scan(&invocation.RunID, &invocation.InvocationID, &invocation.SessionID, &invocation.ExecutionID,
		&invocation.AgentID, &invocation.CallID, &invocation.Name, &arguments, &invocation.Status, &output, &updatedAt); err != nil {
		return storage.ToolInvocation{}, fmt.Errorf("load tool invocation: %w", err)
	}
	invocation.Arguments = append(json.RawMessage(nil), arguments...)
	invocation.Output = append(json.RawMessage(nil), output...)
	invocation.UpdatedAt = time.Unix(0, updatedAt)
	return invocation, nil
}

func (s *Store) GetToolInvocation(ctx context.Context, runID, invocationID string) (storage.ToolInvocation, error) {
	if s == nil || s.pool == nil {
		return storage.ToolInvocation{}, errors.New("postgres session store is not open")
	}
	return scanToolInvocation(s.pool.QueryRow(ctx, `
		SELECT run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations WHERE run_id = $1 AND invocation_id = $2
	`, runID, invocationID))
}

func (s *Store) GetToolInvocationForSession(ctx context.Context, sessionID, invocationID string) (storage.ToolInvocation, error) {
	if s == nil || s.pool == nil {
		return storage.ToolInvocation{}, errors.New("postgres session store is not open")
	}
	return scanToolInvocation(s.pool.QueryRow(ctx, `
		SELECT run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations WHERE session_id = $1 AND invocation_id = $2 ORDER BY updated_at DESC LIMIT 1
	`, sessionID, invocationID))
}

func (s *Store) PendingToolInvocations(ctx context.Context, sessionID, executionID string) ([]storage.ToolInvocation, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("postgres session store is not open")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT run_id, invocation_id, session_id, execution_id, agent_id, call_id, name, arguments, status, output, updated_at
		FROM tool_invocations
		WHERE session_id = $1 AND execution_id = $2 AND status IN ($3, $4)
		ORDER BY updated_at, run_id, invocation_id
	`, sessionID, executionID, storage.ToolInvocationRunning, storage.ToolInvocationUnknown)
	if err != nil {
		return nil, fmt.Errorf("list pending tool invocations: %w", err)
	}
	defer rows.Close()

	var invocations []storage.ToolInvocation
	for rows.Next() {
		inv, err := scanToolInvocation(rows)
		if err != nil {
			return nil, fmt.Errorf("read pending tool invocation: %w", err)
		}
		invocations = append(invocations, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read pending tool invocations: %w", err)
	}
	return invocations, nil
}

func (s *Store) MarkToolInvocationUnknown(ctx context.Context, runID, invocationID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var sessionID, status string
	err = tx.QueryRow(ctx, `
		SELECT session_id, status FROM tool_invocations
		WHERE run_id = $1 AND invocation_id = $2 FOR UPDATE
	`, runID, invocationID).Scan(&sessionID, &status)
	if err != nil {
		return fmt.Errorf("load tool invocation: %w", err)
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if status == storage.ToolInvocationUnknown {
		return tx.Commit(ctx)
	}
	if status != storage.ToolInvocationRunning && status != storage.ToolInvocationRetry {
		return fmt.Errorf("tool invocation is %q, not running or awaiting retry", status)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE tool_invocations SET status = $1, updated_at = $2
		WHERE run_id = $3 AND invocation_id = $4 AND status = $5
	`, storage.ToolInvocationUnknown, time.Now().UnixNano(), runID, invocationID, status); err != nil {
		return fmt.Errorf("mark tool invocation outcome unknown: %w", err)
	}
	return tx.Commit(ctx)
}

func (s *Store) ClaimToolInvocationRetry(ctx context.Context, runID, invocationID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var sessionID string
	err = tx.QueryRow(ctx, `
		SELECT session_id FROM tool_invocations WHERE run_id = $1 AND invocation_id = $2 FOR UPDATE
	`, runID, invocationID).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("tool invocation retry is no longer available")
	}
	if err != nil {
		return fmt.Errorf("load tool invocation retry: %w", err)
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tool_invocations SET status = $1, updated_at = $2
		WHERE run_id = $3 AND invocation_id = $4 AND status = $5
	`, storage.ToolInvocationRunning, time.Now().UnixNano(), runID, invocationID, storage.ToolInvocationRetry)
	if err != nil {
		return fmt.Errorf("claim tool invocation retry: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("tool invocation retry is no longer available")
	}
	return tx.Commit(ctx)
}

func (s *Store) SaveToolInvocationOutput(ctx context.Context, runID, invocationID, status string, output json.RawMessage) error {
	if status != storage.ToolInvocationCompleted && status != storage.ToolInvocationSkipped {
		return fmt.Errorf("unsupported completed tool invocation status %q", status)
	}
	if !json.Valid(output) {
		return errors.New("tool invocation output must be valid JSON")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var sessionID string
	err = tx.QueryRow(ctx, `
		SELECT session_id FROM tool_invocations WHERE run_id = $1 AND invocation_id = $2 FOR UPDATE
	`, runID, invocationID).Scan(&sessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("tool invocation is no longer in a writable state")
	}
	if err != nil {
		return fmt.Errorf("load tool invocation output target: %w", err)
	}
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE tool_invocations SET status = $1, output = $2, updated_at = $3
		WHERE run_id = $4 AND invocation_id = $5 AND status IN ($6, $7, $8)
	`, status, []byte(output), time.Now().UnixNano(), runID, invocationID,
		storage.ToolInvocationRunning, storage.ToolInvocationRetry, storage.ToolInvocationUnknown)
	if err != nil {
		return fmt.Errorf("save tool invocation output: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("tool invocation is no longer in a writable state")
	}
	return tx.Commit(ctx)
}

func (s *Store) ResolveToolInvocation(ctx context.Context, sessionID, runID, invocationID, resolution string, output json.RawMessage) error {
	if resolution != storage.ToolInvocationRetry && resolution != storage.ToolInvocationSkipped {
		return fmt.Errorf("unsupported tool invocation resolution %q", resolution)
	}
	if resolution == storage.ToolInvocationSkipped && !json.Valid(output) {
		return errors.New("skipped tool invocation output must be valid JSON")
	}
	var savedOutput []byte
	if len(output) > 0 {
		savedOutput = []byte(output)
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
		UPDATE tool_invocations SET status = $1, output = $2, updated_at = $3
		WHERE session_id = $4 AND run_id = $5 AND invocation_id = $6 AND status = $7
	`, resolution, savedOutput, time.Now().UnixNano(), sessionID, runID, invocationID, storage.ToolInvocationUnknown)
	if err != nil {
		return fmt.Errorf("resolve tool invocation: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("tool invocation is not awaiting recovery")
	}
	return tx.Commit(ctx)
}

func (s *Store) DeleteToolInvocationsForSession(ctx context.Context, sessionID string) error {
	if s == nil || s.pool == nil || sessionID == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := checkLeaseFenceTx(ctx, tx, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tool_invocations WHERE session_id = $1`, sessionID); err != nil {
		return fmt.Errorf("delete tool invocations for session %q: %w", sessionID, err)
	}
	return tx.Commit(ctx)
}
