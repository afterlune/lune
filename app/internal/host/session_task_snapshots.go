package core

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// SessionTaskSnapshot summarizes durable and in-memory task state for a
// session without opening a runtime or scheduling queued work.
type SessionTaskSnapshot struct {
	SessionID   string     `json:"sessionId"`
	Status      TaskStatus `json:"status"`
	ExecutionID string     `json:"executionId,omitempty"`
	QueueCount  int        `json:"queueCount,omitempty"`
}

// ListSessionTaskSnapshots returns task status for sessions in this Core's
// workspace. It is suitable for dashboards and does not start work.
func (c *Core) ListSessionTaskSnapshots(ctx context.Context) ([]SessionTaskSnapshot, error) {
	if c == nil || ctx == nil {
		return nil, errors.New("core and context are required")
	}
	return listTaskSnapshots(ctx, c.turns, c.workspace, c.StateForSession, c.checkpoints.taskCheckpoint)
}

func listTaskSnapshots(ctx context.Context, store storage.TaskSnapshotReader, workspace string, current func(string) (TaskState, bool), checkpoint func(context.Context, string) (taskCheckpoint, error)) ([]SessionTaskSnapshot, error) {
	const pageSize = 100
	var snapshots []SessionTaskSnapshot
	for offset := 0; ; {
		sessionIDs, err := store.ListIDsPage(ctx, workspace, offset, pageSize, true)
		if err != nil {
			return nil, err
		}
		for _, sessionID := range sessionIDs {
			queued, err := store.QueuedTurns(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			state, err := projectTask(ctx, sessionID, queued, current, checkpoint)
			if err != nil {
				return nil, err
			}
			snapshots = append(snapshots, SessionTaskSnapshot{SessionID: sessionID, Status: state.Status, ExecutionID: state.ExecutionID, QueueCount: len(queued)})
		}
		offset += len(sessionIDs)
		if len(sessionIDs) < pageSize {
			return snapshots, nil
		}
	}
}

type taskCheckpoint struct {
	executionID string
	completed   bool
}

func (r checkpointReader) taskCheckpoint(ctx context.Context, sessionID string) (taskCheckpoint, error) {
	cp, err := r.CheckpointForSession(ctx, sessionID)
	if errors.Is(err, storage.ErrNotFound) {
		return taskCheckpoint{}, nil
	}
	if err != nil {
		return taskCheckpoint{}, err
	}
	return taskCheckpoint{executionID: cp.State.ExecutionID, completed: cp.Completed}, nil
}

// Only a running task is authoritative in memory. History belongs to turn receipts.
func projectTask(ctx context.Context, id string, queue []storage.QueuedTurn, current func(string) (TaskState, bool), checkpoint func(context.Context, string) (taskCheckpoint, error)) (TaskState, error) {
	if state, ok := current(id); ok && state.Status == TaskRunning {
		return state, nil
	}
	cp, err := checkpoint(ctx, id)
	if err != nil {
		return TaskState{}, err
	}
	state := TaskState{SessionID: id, Status: TaskIdle}
	if cp.executionID != "" && !cp.completed {
		state.ExecutionID, state.Status = cp.executionID, TaskPaused
	}
	for _, q := range queue {
		if state.ExecutionID != "" && state.ExecutionID != q.ExecutionID {
			continue
		}
		switch q.Status {
		case storage.QueuedTurnActive, storage.QueuedTurnQueued:
			state.Status = TaskQueued
		case storage.QueuedTurnPaused:
			state.Status = TaskPaused
			if cp.completed && cp.executionID == q.ExecutionID {
				state.Status = TaskQueued
			}
		default:
			continue
		}
		state.QueueID, state.ExecutionID = q.QueueID, q.ExecutionID
		break
	}
	return state, nil
}
