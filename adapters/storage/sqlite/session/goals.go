package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/storage"
)

type GoalStatus = storage.GoalStatus

const (
	GoalActive        = storage.GoalActive
	GoalPaused        = storage.GoalPaused
	GoalBlocked       = storage.GoalBlocked
	GoalBudgetLimited = storage.GoalBudgetLimited
	GoalComplete      = storage.GoalComplete
)

type Goal = storage.Goal

func (s *Store) Goal(ctx context.Context, sessionID string) (*Goal, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM session_goals WHERE session_id = ?`, sessionID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) { return nil, nil }
	if err != nil { return nil, fmt.Errorf("read goal: %w", err) }
	var goal Goal
	if err := json.Unmarshal(data, &goal); err != nil { return nil, err }
	return &goal, nil
}

// ModifyGoal commits the mutation, optional usage receipt, and public event in
// one transaction. Usage receipts survive completed execution cleanup.
func (s *Store) ModifyGoal(ctx context.Context, sessionID, requestKey string, mutate func(*Goal) (*Goal, error), event func(*Goal) json.RawMessage) (*Goal, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil { return nil, false, err }
	defer tx.Rollback()
	var data []byte
	var previous *Goal
	err = tx.QueryRowContext(ctx, `SELECT data FROM session_goals WHERE session_id = ?`, sessionID).Scan(&data)
	if err == nil {
		previous = &Goal{}
		if err := json.Unmarshal(data, previous); err != nil { return nil, false, err }
	} else if !errors.Is(err, sql.ErrNoRows) { return nil, false, err }
	if requestKey != "" {
		if previous == nil { return nil, false, nil }
		result, err := tx.ExecContext(ctx, `INSERT INTO goal_usage(goal_id, request_key) VALUES(?, ?) ON CONFLICT DO NOTHING`, previous.ID, requestKey)
		if err != nil { return nil, false, err }
		count, _ := result.RowsAffected()
		if count == 0 { return previous, false, nil }
	}
	next, err := mutate(previous)
	if err != nil { return nil, false, err }
	if next == nil {
		if previous != nil {
			if _, err = tx.ExecContext(ctx, `DELETE FROM goal_usage WHERE goal_id = ?`, previous.ID); err != nil { return nil, false, err }
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM session_goals WHERE session_id = ?`, sessionID)
	} else {
		if previous != nil && previous.ID != next.ID {
			if _, err = tx.ExecContext(ctx, `DELETE FROM goal_usage WHERE goal_id = ?`, previous.ID); err != nil { return nil, false, err }
		}
		data, err = json.Marshal(next)
		if err != nil { return nil, false, err }
		_, err = tx.ExecContext(ctx, `INSERT INTO session_goals(session_id, goal_id, data) VALUES(?, ?, ?)
			ON CONFLICT(session_id) DO UPDATE SET goal_id=excluded.goal_id, data=excluded.data`, sessionID, next.ID, data)
	}
	if err != nil { return nil, false, err }
	if _, err = tx.ExecContext(ctx, `INSERT INTO runtime_events(session_id, payload, created_at) VALUES(?, ?, ?)`, sessionID, []byte(event(next)), time.Now().UnixNano()); err != nil { return nil, false, err }
	if err := tx.Commit(); err != nil { return nil, false, err }
	return next, true, nil
}
