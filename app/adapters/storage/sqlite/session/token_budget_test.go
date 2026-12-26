package session

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func commitTestMeasurement(ctx context.Context, store storage.UsageStore, session, execution string, id, tokens int64) error {
	return store.CommitUsage(ctx, session, "ws", storage.UsageWrite{
		Key: storage.UsageKey{ExecutionID: execution, RequestID: "test"}, ReservationID: id, ActualTokens: tokens,
		Build: func(previous json.RawMessage, dup bool) (storage.UsageChange, error) {
			return storage.UsageChange{Projection: previous, Record: json.RawMessage("{}"), Event: json.RawMessage("{}")}, nil
		},
	})
}

func TestExecutionTokenBudgetReconcilesAndPreservesUnknownReservations(t *testing.T) {
	store, path := openTestStore(t)
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{ID: "session", Workspace: "ws", Data: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetExecutionTokenBudget(ctx, "session", "execution", 100); err != nil {
		t.Fatal(err)
	}
	first, allowed, err := store.ReserveExecutionTokens(ctx, "execution", 20, 60)
	if err != nil || !allowed || first.OutputLimit != 60 || first.OutputWasLimited {
		t.Fatalf("first reservation = %#v, allowed=%v, error=%v", first, allowed, err)
	}
	unknown, allowed, err := store.ReserveExecutionTokens(ctx, "execution", 10, 80)
	if err != nil || !allowed || unknown.OutputLimit != 10 || !unknown.OutputWasLimited {
		t.Fatalf("parallel reservation = %#v, allowed=%v, error=%v", unknown, allowed, err)
	}
	if _, allowed, err := store.ReserveExecutionTokens(ctx, "execution", 1, 1); err != nil || allowed {
		t.Fatalf("reservation beyond shared cap allowed=%v, error=%v", allowed, err)
	}
	if err := commitTestMeasurement(ctx, store, "session", "execution", first.ID, 70); err != nil {
		t.Fatalf("settle measured usage: %v", err)
	}
	if err := commitTestMeasurement(ctx, store, "session", "execution", first.ID, 70); err != nil {
		t.Fatalf("repeat settlement: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatalf("reopen token ledger: %v", err)
	}
	defer store.Close()
	if _, allowed, err := store.ReserveExecutionTokens(ctx, "execution", 10, 1); err != nil || allowed {
		t.Fatalf("unsettled reservation was not retained after restart: allowed=%v, error=%v", allowed, err)
	}
	if err := store.SetExecutionTokenBudget(ctx, "session", "execution", 150); err != nil {
		t.Fatalf("raise absolute cap: %v", err)
	}
	resumed, allowed, err := store.ReserveExecutionTokens(ctx, "execution", 10, 100)
	if err != nil || !allowed || resumed.OutputLimit != 50 {
		t.Fatalf("reservation after raising cap = %#v, allowed=%v, error=%v", resumed, allowed, err)
	}
}

func TestExecutionTokenBudgetReservationsAreAtomicAcrossConcurrentBranches(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	if err := store.SetExecutionTokenBudget(ctx, "session", "parallel", 100); err != nil {
		t.Fatal(err)
	}
	const callers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, allowed, err := store.ReserveExecutionTokens(ctx, "parallel", 10, 100)
			if err != nil {
				t.Errorf("reserve tokens: %v", err)
				return
			}
			if allowed {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowedCount != 1 {
		t.Fatalf("successful concurrent reservations = %d, want 1", allowedCount)
	}
}

func TestDeletingSessionClearsItsExecutionTokenLedgers(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	if err := store.Create(ctx, Snapshot{ID: "session-delete", Workspace: "workspace", Data: []byte(`{"history":null}`)}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetExecutionTokenBudget(ctx, "session-delete", "execution-delete", 100); err != nil {
		t.Fatal(err)
	}
	if _, allowed, err := store.ReserveExecutionTokens(ctx, "execution-delete", 10, 20); err != nil || !allowed {
		t.Fatalf("reserve before delete: allowed=%v, error=%v", allowed, err)
	}
	if deleted, err := store.Delete(ctx, "workspace", storage.SessionDeletion{ID: "session-delete"}); err != nil || !deleted {
		t.Fatalf("Delete session: deleted=%v, error=%v", deleted, err)
	}
	var budgets, reservations int
	if err := store.db.QueryRow(`SELECT count(*) FROM execution_token_budgets WHERE session_id = ?`, "session-delete").Scan(&budgets); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM execution_token_reservations WHERE execution_id = ?`, "execution-delete").Scan(&reservations); err != nil {
		t.Fatal(err)
	}
	if budgets != 0 || reservations != 0 {
		t.Fatalf("deleted session retained %d budget rows and %d reservations", budgets, reservations)
	}
}

func TestUnlimitedUsageCountsWhenBudgetIsRestored(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			s := completionStore(t, backend)
			ctx := t.Context()
			if err := s.Create(ctx, Snapshot{ID: "s", Workspace: "ws", Data: json.RawMessage("{}")}); err != nil {
				t.Fatal(err)
			}
			set := func(n int64) {
				t.Helper()
				if err := s.SetExecutionTokenBudget(ctx, "s", "e", n); err != nil {
					t.Fatal(err)
				}
			}
			set(0)
			first, ok, err := s.ReserveExecutionTokens(ctx, "e", 10, 100)
			if err != nil || !ok || first.ID == 0 || first.OutputLimit != 100 {
				t.Fatal(first, ok, err)
			}
			if err := commitTestMeasurement(ctx, s, "s", "e", first.ID, 90); err != nil {
				t.Fatal(err)
			}
			if err := commitTestMeasurement(ctx, s, "s", "e", first.ID, 10); err == nil {
				t.Fatal("conflicting settlement accepted")
			}
			set(100)
			r, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 100)
			if err != nil || !ok || r.OutputLimit != 9 || !r.OutputWasLimited {
				t.Fatal(r, ok, err)
			}
			set(0)
			if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 5, 5); err != nil || !ok {
				t.Fatal(ok, err)
			}
			set(110)
			if _, ok, err := s.ReserveExecutionTokens(ctx, "e", 1, 1); err != nil || ok {
				t.Fatal("lost unsettled reservations", err)
			}
		})
	}
}
