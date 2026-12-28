package bootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/subagent"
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
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("first"), meteredGoalResponse("second"), meteredGoalResponse("third")}}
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
	// The failed write returns to the worker before it releases the attempt.
	for rt.IsSessionRunning(id) {
		select {
		case <-time.After(time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if saved, err := rt.Goals.Store().Get(ctx, id); err != nil || saved == nil || saved.Revision != g.Revision || saved.EmptyTurns != 0 || saved.TokensUsed != 0 {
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
		if final == nil || final.ID != g.ID || final.TokensUsed != 24 || final.CachedTokens != 12 || final.EmptyTurns != 3 || final.Status != goals.StatusBlocked {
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

func meteredGoalResponse(text string) *model.ModelResponse {
	r := completedText(text)
	r.Usage = model.ResponseUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12, InputTokensDetails: model.TokenInputDetails{CachedTokens: 4}}
	return r
}

func TestGoalBudgetRequiresExplicitResume(t *testing.T) {
	ctx := t.Context()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("first"), meteredGoalResponse("second")}}
	r := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
	defer r.Shutdown(context.Background())
	id := mustCreatePlanSession(t, r)
	limit := int64(8)
	if _, err := r.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test", TokenBudget: &limit, PermissionMode: core.PermissionReadOnly, NoInteractiveDecisions: true}); err != nil {
		t.Fatal(err)
	}
	g := awaitGoalIdle(t, r, id)
	if g == nil || g.Status != goals.StatusBudgetLimited || g.TokensUsed != 8 || g.CachedTokens != 4 {
		t.Fatal(g)
	}
	if _, err := r.ResumeGoal(ctx, id); err == nil {
		t.Fatal("resumed an exhausted budget")
	}
	limit = 9
	g, err := r.SetGoalBudget(ctx, id, &limit)
	if err != nil || g.Status != goals.StatusPaused || len(p.snapshotRequests()) != 1 {
		t.Fatal(g, err)
	}
	other := goals.NewManager(r.Core)
	if _, err = other.Resume(ctx, id, goals.ResumeOptions{PermissionMode: core.PermissionFullAccess}); err != nil {
		t.Fatal(err)
	}
	g = awaitGoalIdle(t, r, id)
	if g == nil || g.Status != goals.StatusBudgetLimited || g.TokensUsed != 16 || g.CachedTokens != 8 {
		t.Fatal(g)
	}
	calls := p.snapshotRequests()
	if len(calls) != 2 {
		t.Fatal(len(calls))
	}
	assertGoalCeiling(t, calls[1])
}

func TestGoalBudgetIncludesAllDelegatedUsage(t *testing.T) {
	project, _ := testProjectWithProvider()
	project.Runtime.MaxParallelAgents = 2
	provider := &treeProvider{parallel: make(chan struct{})}
	r, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider}}, SubagentOptions: &subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 2}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown(context.Background())
	id := mustCreatePlanSession(t, r)
	limit := int64(1)
	if _, err := r.CreateGoal(t.Context(), id, goals.CreateOptions{Objective: "root-work", TokenBudget: &limit}); err != nil {
		t.Fatal(err)
	}
	g := awaitGoalIdle(t, r, id)
	saved, err := r.GetSession(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if g.Status != goals.StatusBudgetLimited || len(saved.AgentUsage) != 3 || g.TokensUsed != int64(len(provider.requests))*3 || saved.TaskUsage.Total != g.TokensUsed {
		t.Fatalf("goal=%+v task=%+v calls=%d", g, saved.TaskUsage, len(provider.requests))
	}
}

func TestGoalBudgetAcrossPause(t *testing.T) {
	for _, action := range []string{"resume", "discard", "parked", "clear", "clear-recovery"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			first := meteredGoalResponse("")
			first.Output = []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "wait", Name: "plan_pause", Arguments: "{}"}}
			p := &planRuntimeProvider{responses: []*model.ModelResponse{first, meteredGoalResponse("done")}}
			r := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil, planPauseRegistration())
			defer r.Shutdown(context.Background())
			id := mustCreatePlanSession(t, r)
			limit := int64(12)
			if _, err := r.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test", TokenBudget: &limit}); err != nil {
				t.Fatal(err)
			}
			session, err := r.OpenSessionRuntime(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close(context.Background())
			rows, err := r.QueuedTurns(ctx, id)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			result, err := session.WaitTurn(ctx, rows[0].ExecutionID)
			if err != nil || result.Status != core.TaskPaused {
				t.Fatal(result, err)
			}
			if g, err := r.GetGoal(ctx, id); err != nil || g.TokensUsed != 0 {
				t.Fatal(g, err)
			}
			if action == "discard" {
				if ok, err := session.DiscardPaused(ctx); err != nil || !ok {
					t.Fatal(ok, err)
				}
				g := awaitGoalIdle(t, r, id)
				if g.Status != goals.StatusPaused || g.TokensUsed != 8 || g.CachedTokens != 4 {
					t.Fatal(g)
				}
				return
			}
			waits, err := r.PendingExternalWaits(ctx, id)
			if err != nil || len(waits) != 1 {
				t.Fatal(waits, err)
			}
			if action == "clear" || action == "clear-recovery" {
				if action == "clear" {
					if err := r.ClearGoal(ctx, id); err != nil {
						t.Fatal(err)
					}
				} else {
					// Simulate process loss between committing the clear and interrupting the worker.
					if _, err := r.Goals.Store().Mutate(ctx, id, "", func(*goals.Goal) (*goals.Goal, error) { return nil, nil }); err != nil {
						t.Fatal(err)
					}
					reopened, err := r.OpenSessionRuntime(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					defer reopened.Close(context.Background())
				}
				if g, err := r.GetGoal(ctx, id); err != nil || g != nil {
					t.Fatal("cleared goal reappeared", err)
				}
				if waits2, err := r.PendingExternalWaits(ctx, id); err != nil || len(waits2) != 1 || waits2[0].ID != waits[0].ID {
					t.Fatal("cleared goal lost checkpoint", err)
				}
				if err := r.CompleteExternalWait(ctx, id, waits[0].ID, core.ExternalWaitResult{Output: "late"}); !errors.Is(err, goals.ErrStaleGoal) {
					t.Fatal("cleared goal accepted reply", err)
				}
				if len(p.snapshotRequests()) != 1 {
					t.Fatal("cleared task ran again")
				}
				return
			}
			if action == "parked" {
				if _, err := r.PauseGoal(ctx, id); err != nil {
					t.Fatal(err)
				}
				if err := r.CompleteExternalWait(ctx, id, waits[0].ID, core.ExternalWaitResult{Output: "early"}); err == nil {
					t.Fatal("accepted reply while goal paused")
				}
				if _, err := r.ResumeGoal(ctx, id, goals.ResumeOptions{PermissionMode: core.PermissionReadOnly}); err != nil {
					t.Fatal(err)
				}
				parked, err := r.QueuedTurns(ctx, id)
				if err != nil || len(parked) != 1 || parked[0].Status != storage.QueuedTurnPaused || parked[0].ExecutionID != rows[0].ExecutionID {
					t.Fatal("lost original pause", err)
				}
				same, err := r.PendingExternalWaits(ctx, id)
				if err != nil || len(same) != 1 || same[0].ID != waits[0].ID {
					t.Fatal("wait replaced", err)
				}
			}
			if err := r.CompleteExternalWait(ctx, id, waits[0].ID, core.ExternalWaitResult{Output: "done"}); err != nil {
				t.Fatal(err)
			}
			// Completing the external wait schedules recovery itself.
			g := awaitGoalIdle(t, r, id)
			if turn, ok, err := r.TurnResult(ctx, id, rows[0].ExecutionID); err != nil || !ok || turn.Status != "completed" {
				t.Fatal(turn, err)
			}
			if g.Status != goals.StatusBudgetLimited || g.TokensUsed != 16 || g.CachedTokens != 8 {
				t.Fatal(g)
			}
		})
	}
}

func TestOrdinaryTurnCountsTowardsActiveGoal(t *testing.T) {
	ctx := t.Context()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("answer")}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
	defer rt.Shutdown(context.Background())
	id := mustCreatePlanSession(t, rt)
	limit := int64(7)
	_, err := rt.Goals.Store().Mutate(ctx, id, "", func(*goals.Goal) (*goals.Goal, error) {
		return &goals.Goal{ID: "g", Revision: 1, Status: goals.StatusActive, Objective: "finish", TokenBudget: &limit}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("ordinary")
	result, err := rt.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input})
	if err != nil || result.Status != core.TaskCompleted {
		t.Fatal(result, err)
	}
	g := awaitGoalIdle(t, rt, id)
	if g.Status != goals.StatusBudgetLimited || g.TokensUsed != 8 || g.CachedTokens != 4 || len(p.snapshotRequests()) != 1 {
		t.Fatal(g)
	}
}

func TestExplicitGoalDecisionWinsAtBudgetBoundary(t *testing.T) {
	for _, status := range []goals.Status{goals.StatusComplete, goals.StatusBlocked} {
		t.Run(string(status), func(t *testing.T) {
			first := meteredGoalResponse("")
			first.Output = []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "goal1", Name: "update_goal", Arguments: "{\"status\":\"" + string(status) + "\",\"reason\":\"checked\"}"}}
			p := &planRuntimeProvider{responses: []*model.ModelResponse{first, meteredGoalResponse("final")}}
			rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil)
			defer rt.Shutdown(context.Background())
			id := mustCreatePlanSession(t, rt)
			budget := int64(8)
			if _, err := rt.CreateGoal(t.Context(), id, goals.CreateOptions{Objective: "test", TokenBudget: &budget}); err != nil {
				t.Fatal(err)
			}
			g := awaitGoalIdle(t, rt, id)
			if g.Status != status || g.TokensUsed != 16 || g.CachedTokens != 8 || g.StopReason != "checked" {
				t.Fatalf("goal decision lost: %+v", g)
			}
		})
	}
}

const committedExitCode = 73

type exitAfterFollowUp struct{ storage.SessionStore }

func (s exitAfterFollowUp) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	cursor, err := s.SessionStore.CompleteQueuedTurn(ctx, turn)
	if err == nil && turn.FollowUp != nil {
		// Only the child test process uses this store. Stop between commit
		// and in-memory publication, checkpoint cleanup or the next claim.
		os.Exit(committedExitCode)
	}
	return cursor, err
}

func TestGoalCrashAfterCommit(t *testing.T) {
	const childKey = "LUNE_TEST_GOAL_CRASH_DIR"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if dir := os.Getenv(childKey); dir != "" {
		db, err := sqlite.Open(ctx, filepath.Join(dir, "state"), sqlite.Options{Exclusive: true})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("before crash")}}
		rt := newPlanCodingRuntime(t, filepath.Join(dir, "project"), db.StateDir(), p, exitAfterFollowUp{db.Session()})
		defer rt.Shutdown(context.Background())
		id := mustCreatePlanSession(t, rt)
		if err := os.WriteFile(filepath.Join(dir, "id"), []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
		limit := int64(16)
		if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "review", TokenBudget: &limit, PermissionMode: core.PermissionReadOnly, NoInteractiveDecisions: true}); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		t.Fatal("did not reach the post-commit crash point")
	}

	root := t.TempDir()
	workspace := filepath.Join(root, "project")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGoalCrashAfterCommit$")
	child.Env = append(os.Environ(), childKey+"="+root)
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != committedExitCode {
		t.Fatalf("crash fixture: %v %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(root, "id"))
	if err != nil {
		t.Fatal(err)
	}
	id := string(data)
	db, err := sqlite.Open(ctx, filepath.Join(root, "state"), sqlite.Options{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Session().QueuedTurns(ctx, id)
	if err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnQueued {
		t.Fatal(rows, err)
	}
	before, err := goals.NewStore(db.Session()).Get(ctx, id)
	if err != nil || before == nil || before.EmptyTurns != 1 || before.TokensUsed != 8 || before.CachedTokens != 4 {
		t.Fatal(before, err)
	}
	p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("after crash")}}
	rt := newPlanCodingRuntime(t, workspace, db.StateDir(), p, db.Session())
	defer rt.Shutdown(context.Background())
	if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	session, err := rt.OpenSessionRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close(context.Background())
	if res, err := session.WaitTurn(ctx, rows[0].ExecutionID); err != nil || res.Status != core.TaskCompleted {
		t.Fatal(res, err)
	}
	final := awaitGoalIdle(t, rt, id)
	calls := p.snapshotRequests()
	if final.Status != goals.StatusBudgetLimited || final.TokensUsed != 16 || final.CachedTokens != 8 || len(calls) != 1 {
		t.Fatalf("goal=%+v requests=%d", final, len(calls))
	}
	assertGoalCeiling(t, calls[0])
	var results int
	if err := db.DB().QueryRow("SELECT count(*) FROM turn_results WHERE session_id=?", id).Scan(&results); err != nil || results != 2 {
		t.Fatal(results, err)
	}
}
