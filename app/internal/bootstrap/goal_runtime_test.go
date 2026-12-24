package bootstrap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func awaitGoalIdle(t *testing.T, r *Runtime, id string) *goals.Goal {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		queue, err := r.QueuedTurns(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(queue) == 0 && !r.IsSessionRunning(id) {
			g, err := r.GetGoal(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("queue did not reach idle")
		}
	}
}

func TestGoalAndOrdinaryQueue(t *testing.T) {
	for _, action := range []string{"pause", "clear", "continue", "plan"} {
		t.Run(action, func(t *testing.T) {
			p := &queuedPlanProvider{entered: make(chan struct{}), release: make(chan struct{})}
			r := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
			defer r.Shutdown(context.Background())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			id := mustCreatePlanSession(t, r)
			if _, err := r.CreateGoal(ctx, id, goals.CreateOptions{Objective: "finish", PermissionMode: core.PermissionReadOnly, NoInteractiveDecisions: true}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			rows, err := r.QueuedTurns(ctx, id)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			input, _ := core.NewTaskInput("ordinary user turn")
			ordinary, err := r.SubmitTurn(ctx, id, core.TurnRequest{Input: input, PermissionMode: core.PermissionFullAccess, Extensions: plan.TurnExtensions(action == "plan")}, core.QueueInput)
			if err != nil {
				t.Fatal(err)
			}
			manager := goals.NewManager(r.Core)
			switch action {
			case "pause":
				_, err = manager.Pause(ctx, id)
			case "clear":
				err = manager.Clear(ctx, id)
			default:
				close(p.release)
			}
			if err != nil {
				t.Fatal(err)
			}
			goal := awaitGoalIdle(t, r, id)
			user, found, err := r.TurnResult(ctx, id, ordinary.ExecutionID)
			if err != nil || !found || user.Status != string(core.TaskCompleted) {
				t.Fatal("ordinary turn lost", user.Status, err)
			}
			owner, found, err := r.TurnResult(ctx, id, rows[0].ExecutionID)
			if err != nil || !found {
				t.Fatal("missing source result", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.requests) < 2 || !strings.Contains(modelRequestText(p.requests[1]), "ordinary user turn") {
				t.Fatalf("user did not run next: %d calls", len(p.requests))
			}
			switch action {
			case "pause", "clear":
				if owner.Status != string(core.TaskCancelled) || len(p.requests) != 2 {
					t.Fatalf("owner=%s calls=%d", owner.Status, len(p.requests))
				}
				if action == "pause" && (goal == nil || goal.Status != goals.StatusPaused) || action == "clear" && goal != nil {
					t.Fatalf("stale goal: %+v", goal)
				}
			case "continue":
				if owner.Status != "completed" || goal == nil || goal.Status != goals.StatusBlocked || goal.EmptyTurns != 3 || len(p.requests) != 3 {
					t.Fatalf("owner=%s calls=%d goal=%+v", owner.Status, len(p.requests), goal)
				}
				assertGoalCeiling(t, p.requests[2])
			case "plan":
				if len(p.requests) != 2 || goal == nil || goal.Status != goals.StatusPaused {
					t.Fatal("plan scheduled implementation", goal)
				}
			}
		})
	}
}

func assertGoalCeiling(t *testing.T, req model.ModelRequest) {
	t.Helper()
	text := modelRequestText(req)
	last := strings.LastIndex(text, "[Runtime context]")
	if last < 0 || !strings.Contains(text[last:], "Execution permissions: read-only") || !strings.Contains(text[last:], "Non-interactive.") {
		t.Fatal("lost effective permission or interactivity limit")
	}
}

type rejectedContinuation struct {
	storage.SessionStore
	failed chan string
}

func (s rejectedContinuation) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	id, err := s.SessionStore.CompleteQueuedTurn(ctx, turn)
	if err != nil {
		select {
		case s.failed <- turn.ExecutionID:
		default:
		}
	}
	return id, err
}

func TestGoalRecoveryCommitsFollowUpOnlyOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	workspace, dir := t.TempDir(), t.TempDir()
	db, err := sqlite.Open(ctx, dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := rejectedContinuation{db.Session(), make(chan string, 2)}
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("first"), completedText("second"), completedText("third")}}
	rt := newPlanCodingRuntime(t, workspace, dir, provider, store)
	defer rt.Close(context.Background())
	id := mustCreatePlanSession(t, rt)
	if _, err := db.DB().Exec("CREATE TRIGGER reject_next BEFORE INSERT ON queued_turn_inputs WHEN EXISTS(SELECT 1 FROM turn_results) BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
		t.Fatal(err)
	}
	g, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "finish", PermissionMode: core.PermissionReadOnly, NoInteractiveDecisions: true})
	if err != nil {
		t.Fatal(err)
	}
	var original string
	select {
	case original = <-store.failed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if saved, err := rt.Goals.Store().Get(ctx, id); err != nil || saved == nil || saved.Revision != g.Revision || saved.EmptyTurns != 0 {
		t.Fatalf("partial goal change: %+v %v", saved, err)
	}
	if _, found, err := store.TurnResult(ctx, id, original); err != nil || found {
		t.Fatal("partial receipt", err)
	}
	if _, err := db.DB().Exec("DROP TRIGGER reject_next"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(ctx, dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	next := newPlanCodingRuntime(t, workspace, dir, provider, reopened.Session())
	defer next.Shutdown(context.Background())
	if err := next.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		session, err := next.OpenSessionRuntime(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close(context.Background())
		final := awaitGoalIdle(t, next, id)
		if final == nil || final.ID != g.ID || final.EmptyTurns != 3 || final.Status != goals.StatusBlocked {
			t.Fatalf("bad goal after recovery: %+v", final)
		}
	}
	calls := provider.snapshotRequests()
	if len(calls) != 3 {
		t.Fatalf("model re-executed: %d calls", len(calls))
	}
	for _, req := range calls {
		assertGoalCeiling(t, req)
	}
	if result, ok, err := next.TurnResult(ctx, id, original); err != nil || !ok || result.Status != "completed" {
		t.Fatal(result, err)
	}
	var n int
	if err := reopened.DB().QueryRow("SELECT count(*) FROM turn_results WHERE session_id=?", id).Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestStoppingGoalDoesNotInterruptActiveUser(t *testing.T) {
	for _, action := range []string{"pause", "clear"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			p := &queuedPlanProvider{entered: make(chan struct{}), release: make(chan struct{})}
			rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
			defer rt.Shutdown(context.Background())
			id := mustCreatePlanSession(t, rt)
			_, err := rt.Goals.Store().Mutate(ctx, id, "", func(*goals.Goal) (*goals.Goal, error) {
				return &goals.Goal{ID: "g", Revision: 1, Status: goals.StatusActive, Objective: "finish"}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			input, _ := core.NewTaskInput("independent")
			a, err := rt.SubmitTurn(ctx, id, core.TurnRequest{Input: input}, core.StartIfIdle)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			b, err := rt.SubmitTurn(ctx, id, core.TurnRequest{Input: input}, core.QueueInput)
			if err != nil {
				t.Fatal(err)
			}
			if action == "pause" {
				_, err = rt.PauseGoal(ctx, id)
			} else {
				err = rt.ClearGoal(ctx, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			close(p.release)
			awaitGoalIdle(t, rt, id)
			for _, turn := range []core.TurnSubmission{a, b} {
				result, ok, err := rt.TurnResult(ctx, id, turn.ExecutionID)
				if err != nil || !ok || result.Status != "completed" {
					t.Fatalf("user task %s: %s %v", turn.ExecutionID, result.Status, err)
				}
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.requests) != 2 {
				t.Fatalf("unexpected follow-up: %d calls", len(p.requests))
			}
		})
	}
}
