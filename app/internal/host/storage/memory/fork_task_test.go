package memory

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func TestForkPausedTaskCreatesPausedTurnWithSourceFailure(t *testing.T) {
	ctx := context.Background()
	s := NewSessionStore()
	defer s.Close()
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: "s1", QueueID: "q1", ExecutionID: "e1", Request: json.RawMessage(`{"input":1}`), Status: storage.QueuedTurnActive,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s1", QueueID: "q1", ExecutionID: "e1", BudgetReason: "budget-max-tokens", Events: []json.RawMessage{json.RawMessage(`{"kind":"paused"}`)}, ModelFailure: json.RawMessage(`{"message":"model failed"}`)}); err != nil {
		t.Fatal(err)
	}
	fork := testPausedFork(t, s)
	if err := s.ForkPausedTask(ctx, fork); err != nil {
		t.Fatal(err)
	}
	turns, err := s.QueuedTurns(ctx, "s2")
	if err != nil || len(turns) != 1 {
		t.Fatalf("forked turns = %+v, error %v", turns, err)
	}
	if turns[0].QueueID != "q2" || turns[0].ExecutionID != "e2" || turns[0].Status != storage.QueuedTurnPaused {
		t.Fatalf("forked turn = %+v, want paused q2/e2", turns[0])
	}
	result, found, err := s.TurnResult(ctx, "s2", "e2")
	if err != nil || !found {
		t.Fatalf("forked turn result found=%v error=%v", found, err)
	}
	if result.Status != "paused" || result.BudgetReason != "budget-max-tokens" || string(result.ModelFailure) != `{"message":"model failed"}` {
		t.Fatalf("forked turn result = %+v", result)
	}
}

func testPausedFork(t *testing.T, s *SessionStore) storage.PausedFork {
	t.Helper()
	if err := s.SaveCheckpoint(t.Context(), storage.Checkpoint{RunID: "r1", ExecutionID: "e1", Revision: 1, Payload: []byte("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	return storage.PausedFork{
		Source:     storage.CheckpointRef{SessionID: "s1", RunID: "r1", ExecutionID: "e1", Revision: 1},
		Session:    storage.Snapshot{ID: "s2", Workspace: "w", Data: []byte("{}")},
		Checkpoint: storage.Checkpoint{RunID: "r2", ExecutionID: "e2", Revision: 1, Payload: []byte("{}")},
		QueueID:    "q2", Request: []byte(`{"resume":true}`), Event: []byte(`{"kind":"forked"}`),
	}
}
