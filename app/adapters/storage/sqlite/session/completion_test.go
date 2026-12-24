package session

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func seedCompletion(t *testing.T, s storage.SessionStore) storage.TurnCompletion {
	t.Helper()
	ctx := t.Context()
	data := json.RawMessage("{}")
	if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "ws", Data: data}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: data}, data); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"e", "other"} {
		if _, ok, err := s.StartToolInvocation(ctx, storage.ToolInvocation{SessionID: "s", RunID: "run", ExecutionID: id, InvocationID: id, Name: "tool", CallID: id, Arguments: data}); err != nil || !ok {
			t.Fatal(err)
		}
		if err := s.SetExecutionTokenBudget(ctx, "s", id, 10); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.ReserveExecutionTokens(ctx, id, 1, 9); err != nil || !ok {
			t.Fatal(err)
		}
	}
	return storage.TurnCompletion{SessionID: "s", QueueID: "q", ExecutionID: "e", Status: "completed", History: json.RawMessage("[]"), Event: data}
}

func TestTerminalResourceContract(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, status := range []string{"completed", "failed", "cancelled", "discarded"} {
			t.Run(backend+"/"+status, func(t *testing.T) {
				ctx := t.Context()
				s := completionStore(t, backend)
				turn := seedCompletion(t, s)
				if _, err := s.PauseQueuedTurn(ctx, "s", "q", "other", "", turn.Event, nil); err == nil {
					t.Fatal("paused mismatched execution")
				}
				if _, ok, err := s.TurnResult(ctx, "s", "other"); err != nil || ok {
					t.Fatal("incorrect pause receipt", err)
				}
				if _, err := s.PauseQueuedTurn(ctx, "s", "q", "e", "", turn.Event, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 1); err != nil || ok {
					t.Fatalf("pause released reservation: %v", err)
				}
				turn.Status = status
				if _, err := s.CompleteQueuedTurn(ctx, turn); err != nil {
					t.Fatal(err)
				}
				if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
					t.Fatal("second commit succeeded")
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "e"); !errors.Is(err, storage.ErrNotFound) {
					t.Fatalf("stale receipt: %v", err)
				}
				if _, err := s.GetToolInvocationForSession(ctx, "s", "other"); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "other", 1, 1); err != nil || ok {
					t.Fatalf("unrelated budget changed: %v", err)
				}
				if err := s.SetExecutionTokenBudget(ctx, "s", "e", 10); err != nil {
					t.Fatal(err)
				}
				if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 9); err != nil || !ok {
					t.Fatalf("reservation survived: %v", err)
				}
			})
		}
	}
}

func TestCompletionRollback(t *testing.T) {
	for _, op := range []string{"INSERT ON turn_results", "DELETE ON tool_invocations", "DELETE ON execution_token_reservations", "DELETE ON execution_token_budgets", "INSERT ON runtime_events"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			s, _ := openTestStore(t)
			turn := seedCompletion(t, s)
			if _, err := s.db.Exec("CREATE TRIGGER fail_completion BEFORE " + op + " BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CompleteQueuedTurn(ctx, turn); err == nil {
				t.Fatal("unexpected success")
			}
			for table, want := range map[string]int{"turn_results": 0, "queued_turn_inputs": 1, "tool_invocations": 2, "execution_token_budgets": 2, "execution_token_reservations": 2, "runtime_events": 1} {
				var n int
				if err := s.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != want {
					t.Fatalf("%s got %d want %d: %v", table, n, want, err)
				}
			}
			if snap, err := s.Get(ctx, "s", "ws"); err != nil || string(snap.Data) != "{}" {
				t.Fatalf("changed history: %v %v", snap, err)
			}
		})
	}
}

func completionStore(t *testing.T, backend string) storage.SessionStore {
	t.Helper()
	if backend == "sqlite" {
		s, _ := openTestStore(t)
		return s
	}
	s := memory.NewSessionStore()
	t.Cleanup(func() { s.Close() })
	return s
}

func TestDeleteSessionReleasesExecutionResources(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			s := completionStore(t, backend)
			seedCompletion(t, s)
			input := storage.ResumeInput{RunID: "run", InvocationID: "e", CallID: "c", Payload: json.RawMessage("{}")}
			if ok, err := s.PutResumeInput(ctx, "s", input); err != nil || !ok {
				t.Fatalf("save reply: %v", err)
			}
			if ok, err := s.Delete(ctx, "s", "ws"); err != nil || !ok {
				t.Fatalf("delete session: %v", err)
			}
			if inputs, err := s.ResumeInputs(ctx, "s", "run"); err != nil || len(inputs) != 0 {
				t.Fatalf("remaining replies: %d, %v", len(inputs), err)
			}
			// Reusing both execution IDs must allow fresh invocations and reservations.
			seedCompletion(t, s)
		})
	}
}
