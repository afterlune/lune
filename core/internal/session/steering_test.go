package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestInjectQueuedTurnRejectsStaleInputAndRollsBackReceipt(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Create(ctx, Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage(`{"history":null}`)}); err != nil {
		t.Fatal(err)
	}
	event := json.RawMessage(`{"kind":"task_queued"}`)
	for _, id := range []string{"parent", "child"} {
		if _, _, err := store.EnqueueTurn(ctx, QueuedTurn{SessionID: "s", QueueID: id, ExecutionID: id, Request: json.RawMessage(`{"input":"original"}`)}, event); err != nil {
			t.Fatal(err)
		}
	}
	parent, claimed, err := store.ClaimNextQueuedTurn(ctx, "s")
	if err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	child, found, err := store.QueuedTurnByExecutionID(ctx, "s", "child")
	if err != nil || !found {
		t.Fatalf("lookup: %v %v", found, err)
	}
	updated := json.RawMessage(`{"input":"original","injected":[{"execution_id":"child"}]}`)
	event = json.RawMessage(`{"kind":"task_input_injected"}`)
	stale := child
	stale.Request = json.RawMessage(`{"input":"stale"}`)
	if err := store.InjectQueuedTurn(ctx, parent, stale, updated, event); err == nil {
		t.Fatal("accepted stale input")
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_injection BEFORE INSERT ON runtime_events BEGIN SELECT RAISE(ABORT,'event rejected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.InjectQueuedTurn(ctx, parent, child, updated, event); err == nil {
		t.Fatal("expected event failure")
	}
	rows, err := store.QueuedTurns(ctx, "s")
	if err != nil || len(rows) != 2 || string(rows[0].Request) != string(parent.Request) {
		t.Fatalf("queue after rollback: %v %v", rows, err)
	}
	if _, found, err := store.TurnResult(ctx, "s", "child"); err != nil || found {
		t.Fatalf("unexpected receipt: %v %v", found, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER reject_injection`); err != nil {
		t.Fatal(err)
	}
	if err := store.InjectQueuedTurn(ctx, parent, child, updated, event); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	rows, err = store.QueuedTurns(ctx, "s")
	if err != nil || len(rows) != 1 || string(rows[0].Request) != string(updated) {
		t.Fatalf("queue after restart: %v %v", rows, err)
	}
	if result, found, err := store.TurnResult(ctx, "s", "child"); err != nil || !found || result.Status != "completed" {
		t.Fatalf("missing receipt: %v %v", found, err)
	}
}
