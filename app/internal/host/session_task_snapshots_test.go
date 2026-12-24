package core

import (
	"context"
	"encoding/json"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestSessionTaskSnapshotsDoNotStartQueuedWork(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("should remain queued")}}
	client := newProgrammaticCore(t, provider)
	ctx := context.Background()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(storedTurnRequest{Input: json.RawMessage(`"queued request"`)})
	if err != nil {
		t.Fatal(err)
	}
	queued := storage.QueuedTurn{
		SessionID: saved.ID, QueueID: "snapshot-queue", ExecutionID: "snapshot-execution",
		Request: request, Status: storage.QueuedTurnQueued,
	}
	event := mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: saved.ID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: TaskQueued})
	if _, _, err := client.turns.EnqueueTurn(ctx, queued, event); err != nil {
		t.Fatal(err)
	}

	snapshots, err := client.ListSessionTaskSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 || snapshots[0].SessionID != saved.ID || snapshots[0].Status != TaskQueued || snapshots[0].ExecutionID != queued.ExecutionID || snapshots[0].QueueCount != 1 {
		t.Fatalf("task snapshots = %+v", snapshots)
	}
	runtime, err := client.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := runtime.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Task.Status != TaskQueued || len(state.Queue) != 1 {
		t.Fatalf("read-only runtime state = %+v", state)
	}
	if err := runtime.Close(ctx); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	requests := provider.requests
	provider.mu.Unlock()
	if requests != 0 {
		t.Fatalf("read-only snapshots started %d model requests", requests)
	}
}

type snapshotPage struct{}

func (snapshotPage) ListIDsPage(context.Context, string, int, int, bool) ([]string, error) {
	return []string{"running", "waiting"}, nil
}
func (snapshotPage) QueuedTurns(_ context.Context, id string) ([]storage.QueuedTurn, error) {
	return []storage.QueuedTurn{{SessionID: id, ExecutionID: "queued", Status: storage.QueuedTurnQueued}}, nil
}

func TestSnapshotOnlyNeedsReadAccess(t *testing.T) {
	got, err := listTaskSnapshots(t.Context(), snapshotPage{}, "workspace", func(id string) (TaskState, bool) {
		return TaskState{Status: TaskRunning, ExecutionID: "live"}, id == "running"
	}, func(_ context.Context, id string) (taskCheckpoint, error) {
		if id != "waiting" {
			t.Fatal("queried checkpoint of running task")
		}
		return taskCheckpoint{}, nil
	})
	if err != nil || len(got) != 2 || got[0].ExecutionID != "live" || got[0].Status != TaskRunning || got[1].Status != TaskQueued || got[1].ExecutionID != "queued" {
		t.Fatal(got, err)
	}
}

func TestTaskProjectionUsesCheckpointExecution(t *testing.T) {
	for _, tc := range []struct {
		name, queuedID, status string
		completed              bool
		want                   TaskStatus
		wantID                 string
	}{
		{"checkpoint only", "", "", false, TaskPaused, "pending"},
		{"different queued execution", "next", storage.QueuedTurnQueued, false, TaskPaused, "pending"},
		{"resume queued", "pending", storage.QueuedTurnQueued, false, TaskQueued, "pending"},
		{"resume claimed", "pending", storage.QueuedTurnActive, false, TaskQueued, "pending"},
		{"completed awaiting commit", "pending", storage.QueuedTurnPaused, true, TaskQueued, "pending"},
		{"completed without queue", "", "", true, TaskIdle, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queue []storage.QueuedTurn
			if tc.queuedID != "" {
				queue = []storage.QueuedTurn{{ExecutionID: tc.queuedID, Status: tc.status, QueueID: "q"}}
			}
			got, err := projectTask(t.Context(), "s", queue, func(string) (TaskState, bool) { return TaskState{ExecutionID: "old", Status: TaskFailed}, true }, func(context.Context, string) (taskCheckpoint, error) {
				return taskCheckpoint{"pending", tc.completed}, nil
			})
			if err != nil || got.Status != tc.want || got.ExecutionID != tc.wantID || got.QueueID != "" && tc.queuedID != got.ExecutionID {
				t.Fatalf("task=%+v err=%v", got, err)
			}
		})
	}
}
