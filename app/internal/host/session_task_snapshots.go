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
	Retrying    bool       `json:"retrying,omitempty"`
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
	store   storage.TaskSnapshotReader
	current func(string) (TaskState, bool)
}

func (c *Core) taskProjection() taskProjection {
	return taskProjection{store: c.queue.store, current: c.runningTask}
}

func projectQueue(state TaskState, queued []storage.QueuedTurn, checkpointID string) RuntimeState {
	result := RuntimeState{Task: state}
	for _, item := range queued {
		result.Queue = append(result.Queue, QueuedTurnState{Resuming: item.Status == storage.QueuedTurnQueued && item.ExecutionID == checkpointID, QueueID: item.QueueID, Position: item.Position, ExecutionID: item.ExecutionID, Status: item.Status, CreatedAt: item.CreatedAt})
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
		current, ok := p.current(h.SessionID)
		if !ok {
			current = TaskState{}
		}
		state := projectTask(h.SessionID, h.Queue, current, taskCheckpoint{h.CheckpointExecution, h.Completed})
		snapshots = append(snapshots, SessionTaskSnapshot{SessionID: h.SessionID, Status: state.Status, ExecutionID: state.ExecutionID, Retrying: state.Retrying, QueueCount: len(h.Queue)})
	}
	return snapshots, nil
}

type taskCheckpoint struct {
	executionID string
	completed   bool
}

// Only a running task is authoritative in memory. History belongs to turn receipts.
func projectTask(id string, queue []storage.QueuedTurn, running TaskState, cp taskCheckpoint) TaskState {
	if running.Status == TaskRunning {
		// A commit can remove the active row just before the worker publishes
		// the in-process result. Only unqueued work (manual compaction) or a
		// matching claim can still own the session in this snapshot.
		if running.QueueID == "" || slices.ContainsFunc(queue, func(q storage.QueuedTurn) bool {
			return q.QueueID == running.QueueID && q.ExecutionID == running.ExecutionID && q.Status == storage.QueuedTurnActive
		}) {
			return running
		}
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
			state.Retrying = retryPending(q)
			if cp.completed && cp.executionID == q.ExecutionID {
				state.Status = TaskQueued
			}
		default:
			continue
		}
		state.QueueID, state.ExecutionID = q.QueueID, q.ExecutionID
		break
	}
	return state
}
