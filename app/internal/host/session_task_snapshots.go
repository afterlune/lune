package core

import (
	"context"
	"errors"
	"slices"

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
	return c.taskProjection().list(ctx, c.workspace)
}

// taskProjection is a read-only view. Inspection never opens a session,
// claims a queue row, recovers a checkpoint or publishes an event.
type taskProjection struct {
	store      storage.TaskSnapshotReader
	current    func(string) (TaskState, bool)
	checkpoint func(context.Context, string) (taskCheckpoint, error)
}

func (c *Core) taskProjection() taskProjection {
	return taskProjection{store: c.queue.store, current: c.StateForSession, checkpoint: c.checkpoints.taskCheckpoint}
}

func (p taskProjection) read(ctx context.Context, id string) (RuntimeState, error) {
	queued, err := p.store.QueuedTurns(ctx, id)
	if err != nil {
		return RuntimeState{}, err
	}
	state, err := projectTask(ctx, id, queued, p.current, p.checkpoint)
	if err != nil {
		return RuntimeState{}, err
	}
	return projectQueue(state, queued), nil
}
func projectQueue(state TaskState, queued []storage.QueuedTurn) RuntimeState {
	result := RuntimeState{Task: state}
	for _, item := range queued {
		result.Queue = append(result.Queue, QueuedTurnState{QueueID: item.QueueID, Position: item.Position, ExecutionID: item.ExecutionID, Status: item.Status, CreatedAt: item.CreatedAt})
	}
	return result
}

func (p taskProjection) list(ctx context.Context, workspace string) ([]SessionTaskSnapshot, error) {
	headers, err := p.store.TaskHeaders(ctx, workspace)
	if err != nil {
		return nil, err
	}
	snapshots := make([]SessionTaskSnapshot, 0, len(headers))
	for _, h := range headers {
		state, err := projectTask(ctx, h.SessionID, h.Queue, p.current, func(context.Context, string) (taskCheckpoint, error) {
			return taskCheckpoint{h.CheckpointExecution, h.Completed}, nil
		})
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, SessionTaskSnapshot{SessionID: h.SessionID, Status: state.Status, ExecutionID: state.ExecutionID, QueueCount: len(h.Queue)})
	}
	return snapshots, nil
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
	if running, ok := current(id); ok && running.Status == TaskRunning {
		// A commit can remove the active row just before the worker publishes
		// the in-process result. Only unqueued work (manual compaction) or a
		// matching claim can still own the session in this snapshot.
		if running.QueueID == "" || slices.ContainsFunc(queue, func(q storage.QueuedTurn) bool {
			return q.QueueID == running.QueueID && q.ExecutionID == running.ExecutionID && q.Status == storage.QueuedTurnActive
		}) {
			return running, nil
		}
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
