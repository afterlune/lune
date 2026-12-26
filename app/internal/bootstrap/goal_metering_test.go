package bootstrap

import (
	"context"

	"errors"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

type usageFaultStore struct {
	storage.SessionStore
	fault  string
	writes int
}

func (s *usageFaultStore) ExecutionRequestCount(ctx context.Context, id string) (int, error) {
	if s.fault == "count" {
		return 0, errors.New("reservation count failed")
	}
	return s.SessionStore.ExecutionRequestCount(ctx, id)
}

func (s *usageFaultStore) CommitUsage(ctx context.Context, id, workspace string, write storage.UsageWrite) error {
	s.writes++
	if s.fault == "persistent" || s.fault == "transient" && s.writes == 1 {
		return errors.New("usage write failed")
	}
	if err := s.SessionStore.CommitUsage(ctx, id, workspace, write); err != nil {
		return err
	}
	if s.fault == "lost acknowledgement" && s.writes == 1 {
		return errors.New("usage acknowledgement lost")
	}
	return nil
}

func TestGoalUsageWriteFailure(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, fault := range []string{"transient", "persistent", "lost acknowledgement"} {
			t.Run(backend+"/"+fault, func(t *testing.T) {
				ctx := t.Context()
				store := &usageFaultStore{fault: fault, SessionStore: memory.NewSessionStore()}
				if backend == "sqlite" {
					db, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					store.SessionStore = db.Session()
				}
				p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("done"), meteredGoalResponse("extra")}}
				rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, store)
				defer rt.Shutdown(context.Background())
				id := mustCreatePlanSession(t, rt)
				limit := int64(7)
				if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "finish", TokenBudget: &limit}); err != nil {
					t.Fatal(err)
				}
				g := awaitGoalIdle(t, rt, id)
				if g == nil || len(p.snapshotRequests()) != 1 {
					t.Fatalf("unexpected continuation, requests=%d", len(p.snapshotRequests()))
				}
				if fault == "persistent" {
					if g.Status != goals.StatusPaused || !strings.Contains(g.StopReason, "usage") {
						t.Fatalf("goal=%+v", g)
					}
				} else if g.TokensUsed != 8 || g.CachedTokens != 4 || g.Status != goals.StatusBudgetLimited {
					t.Fatalf("goal=%+v", g)
				}
			})
		}
	}
}

func TestOrdinaryTurnFinishesWhenGoalUsageCannotBeSaved(t *testing.T) {
	for _, fault := range []string{"persistent", "count"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := &usageFaultStore{SessionStore: memory.NewSessionStore(), fault: fault}
			p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("answer")}}
			rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, store)
			defer rt.Shutdown(context.Background())
			id := mustCreatePlanSession(t, rt)
			_, err := rt.Goals.Store().Mutate(ctx, id, "", func(*goals.Goal) (*goals.Goal, error) {
				return &goals.Goal{ID: "g", Revision: 1, Status: goals.StatusActive, Objective: "finish"}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			input, err := core.NewTaskInput("ordinary")
			if err != nil {
				t.Fatal(err)
			}
			res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input})
			if err != nil || res.Status != core.TaskCompleted {
				t.Fatal(res.Status, err)
			}
			if g := awaitGoalIdle(t, rt, id); g == nil || g.Status != goals.StatusPaused || len(p.snapshotRequests()) != 1 {
				t.Fatal(g)
			} else if fault == "count" && g.TokensUsed != 8 {
				t.Fatalf("lost measured usage: %+v", g)
			}
		})
	}
}

func TestGoalReactivationStartsFreshEmptyTurnCount(t *testing.T) {
	ctx := t.Context()
	p := &planRuntimeProvider{}
	for range 6 {
		p.responses = append(p.responses, meteredGoalResponse("not done"))
	}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
	defer rt.Shutdown(context.Background())
	id := mustCreatePlanSession(t, rt)
	if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "first", PermissionMode: core.PermissionReadOnly}); err != nil {
		t.Fatal(err)
	}
	first := awaitGoalIdle(t, rt, id)
	if first.Status != goals.StatusBlocked || first.EmptyTurns != 3 {
		t.Fatal(first)
	}
	if _, err := rt.EditGoal(ctx, id, "new objective"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ResumeGoal(ctx, id); err != nil {
		t.Fatal(err)
	}
	g := awaitGoalIdle(t, rt, id)
	if g.EmptyTurns != 3 || g.Status != goals.StatusBlocked || len(p.snapshotRequests()) != 6 || g.TokensUsed != 2*first.TokensUsed || g.PermissionLimit != first.PermissionLimit {
		t.Fatalf("reactivated goal=%+v", g)
	}
}

func TestUsageSettlementDuringPause(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, fault := range []string{"persistent", "transient", "lost acknowledgement"} {
			t.Run(backend+"/"+fault, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				store := &usageFaultStore{SessionStore: memory.NewSessionStore(), fault: fault}
				if backend == "sqlite" {
					db, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					store.SessionStore = db.Session()
				}
				response := meteredGoalResponse("demo")
				response.Output = []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "pause", Name: "plan_pause", Arguments: "{}"}}
				p := &planRuntimeProvider{responses: []*model.ModelResponse{response, completedText("ok")}}
				rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, store, planPauseRegistration())
				defer rt.Shutdown(context.Background())
				id := mustCreatePlanSession(t, rt)
				input, _ := core.NewTaskInput("demo")
				r, err := rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input})
				if r.Status != core.TaskPaused || len(p.snapshotRequests()) != 1 || store.writes != 2 {
					t.Fatal(r.Status, err, store.writes)
				}
				store.fault = ""
				snap, err := store.RecoverySnapshot(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				want := storage.ReservationCounts{Reserved: 1}
				if fault != "persistent" {
					want.Settled = 1
					want.Tokens = 12
				}
				if snap.Reservations[r.ExecutionID] != want || len(snap.Usage) != 1+want.Settled {
					t.Fatalf("ledger=%v records=%d", snap.Reservations, len(snap.Usage))
				}
				if err = core.CheckSession(snap); err != nil {
					t.Fatal(err)
				}
				if repair, err := core.RebuildUsage(snap); err != nil || repair != nil {
					t.Fatal("unexpected repair", err)
				}
				sr, err := rt.OpenSessionRuntime(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				defer sr.Close(context.Background())
				waits, err := sr.PendingExternalWaits(ctx)
				if err != nil || len(waits) != 1 {
					t.Fatal(err)
				}
				if err = sr.CompleteExternalWait(ctx, waits[0].ID, core.ExternalWaitResult{Output: "done"}); err != nil {
					t.Fatal(err)
				}
				done, err := sr.WaitTurn(ctx, r.ExecutionID)
				if err != nil || done.Status != core.TaskCompleted || len(p.snapshotRequests()) != 2 {
					t.Fatal(done.Status, err)
				}
			})
		}
	}
}
