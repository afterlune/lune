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
	if _, _, err := client.sessions.EnqueueTurn(ctx, queued, event); err != nil {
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
	}, func(_ context.Context, id string) (bool, error) {
		if id != "waiting" {
			t.Fatal("queried checkpoint of running task")
		}
		return false, nil
	})
	if err != nil || len(got) != 2 || got[0].ExecutionID != "live" || got[0].Status != TaskRunning || got[1].Status != TaskQueued || got[1].ExecutionID != "queued" {
		t.Fatal(got, err)
	}
}
