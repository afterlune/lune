package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func goalTestTool(w *countingWriteTool, class tool.PermissionClass) tool.Registration {
	return tool.Registration{Tool: w, Metadata: tool.Metadata{
		Category:        planPauseRegistration().Metadata.Category,
		PermissionClass: class, AlwaysVisible: true,
	}}
}

func TestStoppedGoalCannotRunPendingCalls(t *testing.T) {
	for _, action := range []string{"pause", "clear", "fork", "stop queued recovery"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			w := &countingWriteTool{}
			p := &planRuntimeProvider{responses: []*model.ModelResponse{
				{Status: "completed", Output: []model.ResponseOutputItem{
					model.OutputFunctionCall{CallID: "pause", Name: "plan_pause", Arguments: "{}"},
					model.OutputFunctionCall{CallID: "write", Name: "review_tool", Arguments: "{}"},
				}},
				completedText("done"),
			}}
			workspace, state := t.TempDir(), t.TempDir()
			base := memory.NewSessionStore()
			open := func() *Runtime {
				return newPlanCodingRuntime(t, workspace, state, p, base, planPauseRegistration(), goalTestTool(w, tool.PermissionWorkspaceWrite))
			}
			rt := open()
			defer func() { rt.Shutdown(context.Background()) }()
			id := mustCreatePlanSession(t, rt)
			if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test", PermissionMode: core.PermissionWorkspace}); err != nil {
				t.Fatal(err)
			}
			sess, err := rt.OpenSessionRuntime(ctx, id)
			if err != nil {
				t.Fatal(err)
			}

			rows, err := rt.QueuedTurns(ctx, id)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			res, err := sess.WaitTurn(ctx, rows[0].ExecutionID)
			if err != nil || res.Status != core.TaskPaused {
				t.Fatal(err, res.Status)
			}

			if err := sess.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if err := rt.Close(ctx); err != nil {
				t.Fatal(err)
			}
			rt = open()
			switch action {
			case "pause":
				_, err = rt.PauseGoal(ctx, id)
			case "clear":
				err = rt.ClearGoal(ctx, id)
			case "stop queued recovery":
				// A process exits between admitting recovery and claiming it.
				var req map[string]json.RawMessage
				if err := json.Unmarshal(rows[0].Request, &req); err != nil {
					t.Fatal(err)
				}
				req["resume"] = json.RawMessage("true")
				raw, errEncode := json.Marshal(req)
				if errEncode != nil {
					t.Fatal(errEncode)
				}
				if _, err := base.SetQueuedTurnWithEvent(ctx, id, rows[0].QueueID, storage.QueuedTurnQueued, raw, json.RawMessage("{}")); err != nil {
					t.Fatal(err)
				}
				_, err = rt.PauseGoal(ctx, id)
			case "fork":
				if _, err := rt.ForkPausedTask(ctx, id); err == nil {
					t.Fatal("fork accepted a goal-owned checkpoint")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			waits, err := rt.PendingExternalWaits(ctx, id)
			if err != nil || len(waits) != 1 {
				t.Fatal(err, waits)
			}
			if err := rt.CompleteExternalWait(ctx, id, waits[0].ID, core.ExternalWaitResult{Output: "done"}); !errors.Is(err, goals.ErrStaleGoal) {
				t.Errorf("late reply returned %v", err)
			}
			if _, err := rt.ResumeTask(ctx, id); !errors.Is(err, goals.ErrStaleGoal) {
				t.Errorf("explicit recovery returned %v", err)
			}
			if w.calls.Load() != 0 || len(p.snapshotRequests()) != 1 {
				t.Fatalf("writes=%d requests=%d", w.calls.Load(), len(p.snapshotRequests()))
			}
			if rows, err := rt.QueuedTurns(ctx, id); err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnPaused {
				t.Fatalf("lost paused task: %v %v", rows, err)
			}
		})
	}
}

func TestStoppedGoalRejectsLateApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := &countingWriteTool{}
	p := &planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "write", Name: "review_tool", Arguments: "{}"}}},
	}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, nil, goalTestTool(w, tool.PermissionNetwork))
	defer rt.Shutdown(context.Background())
	id := mustCreatePlanSession(t, rt)
	sr, err := rt.OpenSessionRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close(context.Background())
	if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test", PermissionMode: core.PermissionWorkspace}); err != nil {
		t.Fatal(err)
	}
	for {
		state, err := sr.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Queue) == 1 && state.Queue[0].Status == storage.QueuedTurnPaused {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	pending, err := sr.PendingRequests(ctx)
	if err != nil || len(pending) != 1 || pending[0].Approval == nil {
		t.Fatal(pending, err)
	}
	if _, err := rt.PauseGoal(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := sr.ResolveApprovalDecision(ctx, pending[0].Approval.ID, tool.ApprovalAllowSession); !errors.Is(err, goals.ErrStaleGoal) {
		t.Fatal(err)
	}
	saved, err := rt.GetSession(ctx, id)
	if err != nil || len(saved.Approvals) > 0 || w.calls.Load() != 0 {
		t.Fatalf("approvals=%d calls=%d err=%v", len(saved.Approvals), w.calls.Load(), err)
	}
	if _, err := rt.ResumeGoal(ctx, id, goals.ResumeOptions{PermissionMode: core.PermissionReadOnly}); err != nil {
		t.Fatal(err)
	}
	current, err := sr.PendingRequests(ctx)
	if err != nil || len(current) != 1 || current[0].Approval == nil || current[0].Approval.ID != pending[0].Approval.ID {
		t.Fatal("approval was lost", err)
	}
	rows, err := rt.QueuedTurns(ctx, id)
	if err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnPaused {
		t.Fatal("goal did not stay parked", err)
	}
	var request struct {
		Limit string `json:"permission_limit"`
	}
	if err := json.Unmarshal(rows[0].Request, &request); err != nil || request.Limit != string(core.PermissionReadOnly) {
		t.Fatal("lost permission limit", request.Limit, err)
	}
	if len(p.snapshotRequests()) != 1 || w.calls.Load() != 0 {
		t.Fatal("goal resume executed a pending call")
	}

}

func TestOrdinaryPausedForkDetachesGoal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	workspace, state := t.TempDir(), t.TempDir()
	store := memory.NewSessionStore()
	p := &planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "wait", Name: "plan_pause", Arguments: "{}"}}},
		meteredGoalResponse("answer"),
	}}
	rt := newPlanCodingRuntime(t, workspace, state, p, store, planPauseRegistration())
	defer func() { rt.Shutdown(context.Background()) }()
	id := mustCreatePlanSession(t, rt)
	_, err := rt.Goals.Store().Mutate(ctx, id, "", func(*goals.Goal) (*goals.Goal, error) {
		return &goals.Goal{ID: "g", Revision: 1, Status: goals.StatusActive, Objective: "finish"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("ordinary")
	if _, err := rt.RunTask(ctx, core.TaskRequest{Input: input, SessionID: id}); !errors.Is(err, core.ErrTaskPaused) {
		t.Fatal(err)
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rt = newPlanCodingRuntime(t, workspace, state, p, store, planPauseRegistration())
	fork, err := rt.ForkPausedTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{id, fork.ID} {
		waits, err := rt.PendingExternalWaits(ctx, session)
		if err != nil || len(waits) != 1 {
			t.Fatal(waits, err)
		}
		cp, err := store.LoadCheckpoint(ctx, waits[0].RunID)
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			State struct{ Extensions map[string]json.RawMessage }
		}
		if err := json.Unmarshal(cp.Payload, &saved); err != nil {
			t.Fatal(err)
		}
		if _, bound := saved.State.Extensions[goals.ExtensionName]; bound != (session == id) {
			t.Fatalf("session %s goal binding=%t", session, bound)
		}
		if session == fork.ID {
			if err := rt.CompleteExternalWait(ctx, session, waits[0].ID, core.ExternalWaitResult{Output: "done"}); err != nil {
				t.Fatal(err)
			}
			if g := awaitGoalIdle(t, rt, session); g != nil {
				t.Fatal(g)
			}
			result, ok, err := rt.TurnResult(ctx, session, waits[0].ExecutionID)
			if err != nil || !ok || result.Status != string(core.TaskCompleted) {
				t.Fatal(result, err)
			}
		}
	}
	original, err := rt.GetGoal(ctx, id)
	if err != nil || original.TokensUsed != 0 || original.Status != goals.StatusActive {
		t.Fatal(original, err)
	}
}

type pauseCommitFault struct {
	storage.SessionStore
	fail error
}

func (s pauseCommitFault) PauseQueuedTurn(context.Context, storage.TurnPause) error {
	return s.fail
}

func TestPauseGoalReconcilesUncommittedWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*4)
	defer cancel()
	base := memory.NewSessionStore()
	s := pauseCommitFault{base, errors.New("simulated failure")}
	p := &planRuntimeProvider{responses: []*model.ModelResponse{{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "wait", Name: "plan_pause", Arguments: "{}"}}}}}
	workspace, state := t.TempDir(), t.TempDir()
	rt := newPlanCodingRuntime(t, workspace, state, p, s, planPauseRegistration())
	defer rt.Shutdown(context.Background())
	id := mustCreatePlanSession(t, rt)
	sr, err := rt.OpenSessionRuntimeReadOnly(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test"}); err != nil {
		t.Fatal(err)
	}
	before, err := rt.QueuedTurns(ctx, id)
	if err != nil || len(before) != 1 {
		t.Fatal(before, err)
	}
	if _, err := sr.WaitTurn(ctx, before[0].ExecutionID); !errors.Is(err, s.fail) {
		t.Fatalf("expected injected pause failure, got %v", err)
	}
	if err := sr.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(ctx); err != nil {
		t.Fatal(err)
	}
	next := newPlanCodingRuntime(t, workspace, state, p, base, planPauseRegistration())
	defer next.Shutdown(context.Background())

	rows, err := next.QueuedTurns(ctx, id)
	if err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnActive {
		t.Fatal(rows, err)
	}
	if _, err := next.PauseGoal(ctx, id); err != nil {
		t.Fatal(err)
	}
	receipt, ok, err := next.TurnResult(ctx, id, rows[0].ExecutionID)
	if err != nil || !ok || receipt.Status != string(core.TaskPaused) || len(p.snapshotRequests()) != 1 {
		t.Fatal(receipt, ok, err)
	}
}

type followUpBarrier struct {
	storage.SessionStore
	before  bool
	reached chan struct{}
	release chan struct{}
}

func (s *followUpBarrier) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	if turn.FollowUp == nil {
		return s.SessionStore.CompleteQueuedTurn(ctx, turn)
	}
	wait := func() {
		select {
		case s.reached <- struct{}{}:
		default:
		}
		select {
		case <-s.release:
		case <-ctx.Done():
		}
	}
	if s.before {
		wait()
	}
	cursor, err := s.SessionStore.CompleteQueuedTurn(ctx, turn)
	if !s.before {
		wait()
	}
	return cursor, err
}

func TestGoalControlAtFollowUpCommit(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, action := range []string{"cancel", "lower budget"} {
			t.Run(backend+"/"+action, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				s := &followUpBarrier{before: action == "cancel", reached: make(chan struct{}, 1), release: make(chan struct{})}
				if backend == "sqlite" {
					db, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()
					s.SessionStore = db.Session()
				} else {
					s.SessionStore = memory.NewSessionStore()
				}
				p := &planRuntimeProvider{responses: []*model.ModelResponse{meteredGoalResponse("first"), meteredGoalResponse("second"), meteredGoalResponse("third")}}
				rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, s)
				defer rt.Shutdown(context.Background())
				release := sync.OnceFunc(func() { close(s.release) })
				defer release()
				id := mustCreatePlanSession(t, rt)
				sr, err := rt.OpenSessionRuntimeReadOnly(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				defer sr.Close(context.Background())
				if _, err := rt.CreateGoal(ctx, id, goals.CreateOptions{Objective: "test"}); err != nil {
					t.Fatal(err)
				}
				select {
				case <-s.reached:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				var history []byte
				switch action {
				case "cancel":
					// Start cancellation while the worker is inside the atomic completion.
					timer := time.AfterFunc(50*time.Millisecond, release)
					defer timer.Stop()
					ids, err := sr.CancelPendingTurns(ctx)
					if err != nil || len(ids) != 1 {
						t.Fatalf("affected %v err %v", ids, err)
					}
				case "lower budget":
					savedSession, err := rt.GetSession(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					history = savedSession.History
					limit := int64(8)
					saved, err := rt.SetGoalBudget(ctx, id, &limit)
					if err != nil || saved.Status != goals.StatusBudgetLimited {
						t.Errorf("budget change: %v %v", saved, err)
					}
					release()
				}
				g := awaitGoalIdle(t, rt, id)
				if action == "lower budget" {
					after, err := rt.GetSession(ctx, id)
					if err != nil || !bytes.Equal(history, after.History) {
						t.Fatalf("rejected continuation changed history: %v", err)
					}
				}
				if len(p.snapshotRequests()) != 1 || g.TokensUsed != 8 {
					t.Fatalf("goal=%+v calls=%d", g, len(p.snapshotRequests()))
				}
			})
		}
	}
}
