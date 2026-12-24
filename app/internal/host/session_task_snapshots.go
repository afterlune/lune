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
	return listTaskSnapshots(ctx, c.sessions, c.workspace, c.StateForSession, c.hasPending)
}

func listTaskSnapshots(ctx context.Context, store storage.TaskSnapshotReader, workspace string, current func(string) (TaskState, bool), pendingTask func(context.Context, string) (bool, error)) ([]SessionTaskSnapshot, error) {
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
			state, found := current(sessionID)
			if !found {
				state = TaskState{SessionID: sessionID, Status: TaskIdle}
			}
			selected := state.Status == TaskRunning
			for _, item := range queued {
				if selected {
					continue
				}
				switch item.Status {
				case storage.QueuedTurnPaused:
					state = TaskState{SessionID: sessionID, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Status: TaskPaused}
					selected = true
				case storage.QueuedTurnQueued, storage.QueuedTurnActive:
					state = TaskState{SessionID: sessionID, QueueID: item.QueueID, ExecutionID: item.ExecutionID, Status: TaskQueued}
					selected = true
				}
			}
			if state.Status != TaskRunning {
				pending, pendingErr := pendingTask(ctx, sessionID)
				if pendingErr != nil {
					return nil, pendingErr
				}
				recoveryQueued := false
				if pending {
					for _, item := range queued {
						if item.ExecutionID == state.ExecutionID && (item.Status == storage.QueuedTurnQueued || item.Status == storage.QueuedTurnActive) {
							recoveryQueued = true
							break
						}
					}
				}
				if pending && !recoveryQueued {
					state = TaskState{SessionID: sessionID, ExecutionID: state.ExecutionID, Status: TaskPaused}
				}
			}
			snapshots = append(snapshots, SessionTaskSnapshot{SessionID: sessionID, Status: state.Status, ExecutionID: state.ExecutionID, QueueCount: len(queued)})
		}
		offset += len(sessionIDs)
		if len(sessionIDs) < pageSize {
			return snapshots, nil
		}
	}
}
