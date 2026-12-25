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
	if _, _, err := client.queue.store.EnqueueTurn(ctx, queued, event); err != nil {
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
	client.mu.RLock()
	held := client.ownsSessionLocked(saved.ID)
	client.mu.RUnlock()
	if held {
		t.Error("inspection pinned a dormant queue lease")
	}
	provider.mu.Lock()
	requests := provider.requests
	provider.mu.Unlock()
	if requests != 0 {
		t.Fatalf("read-only snapshots started %d model requests", requests)
	}
}

type snapshotPage struct{}

func (snapshotPage) TaskHeaders(context.Context, string) ([]storage.TaskHeader, error) {
	var result []storage.TaskHeader
	for _, id := range []string{"running", "waiting"} {
		result = append(result, storage.TaskHeader{SessionID: id, Queue: []storage.QueuedTurn{{SessionID: id, ExecutionID: "queued", Status: storage.QueuedTurnQueued}}})
	}
	return result, nil
}
func (snapshotPage) QueuedTurns(context.Context, string) ([]storage.QueuedTurn, error) {
	panic("loaded a queue body for a batch snapshot")
}

func TestSnapshotOnlyNeedsReadAccess(t *testing.T) {
	p := taskProjection{store: snapshotPage{}, current: func(id string) (TaskState, bool) {
		return TaskState{Status: TaskRunning, ExecutionID: "live"}, id == "running"
	}, checkpoint: func(_ context.Context, id string) (taskCheckpoint, error) {
		if id != "waiting" {
			t.Fatal("queried checkpoint of running task")
		}
		return taskCheckpoint{}, nil
	}}
	got, err := p.list(t.Context(), "workspace")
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

func TestTaskProjectionNeverRevivesReleasedClaim(t *testing.T) {
	running := TaskState{SessionID: "s", ExecutionID: "original", QueueID: "q", Status: TaskRunning}
	current := func(string) (TaskState, bool) { return running, true }
	checkpoint := func(context.Context, string) (taskCheckpoint, error) { return taskCheckpoint{}, nil }
	active := storage.QueuedTurn{SessionID: "s", ExecutionID: "original", QueueID: "q", Status: storage.QueuedTurnActive}
	queued := storage.QueuedTurn{SessionID: "s", ExecutionID: "next", QueueID: "q2", Status: storage.QueuedTurnQueued}
	paused := active
	paused.Status = storage.QueuedTurnPaused
	for _, tc := range []struct {
		queue     []storage.QueuedTurn
		status    TaskStatus
		execution string
	}{
		{[]storage.QueuedTurn{active, queued}, TaskRunning, "original"},
		{[]storage.QueuedTurn{paused, queued}, TaskPaused, "original"},
		{[]storage.QueuedTurn{queued}, TaskQueued, "next"},
		{nil, TaskIdle, ""},
	} {
		got, err := projectTask(t.Context(), "s", tc.queue, current, checkpoint)
		if err != nil || got.Status != tc.status || got.ExecutionID != tc.execution {
			t.Fatalf("got=%+v err=%v want status=%s execution=%q", got, err, tc.status, tc.execution)
		}
	}
}
