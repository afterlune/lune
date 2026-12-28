package goals

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
)

type fakeGoalHost struct {
	usage        core.UsageTotals
	docs         storage.DocumentStore
	notified     int
	beforeSubmit func(core.SubmissionMode) error
}

func (f *fakeGoalHost) SessionMetadata(_ context.Context, id string) (core.Session, error) {
	return core.Session{ID: id, TaskUsage: f.usage}, nil
}
func (f *fakeGoalHost) ExecutionUsage(_ context.Context, _, executionID string) (core.UsageTotals, bool, error) {
	if f.usage.ExecutionID != executionID {
		return core.UsageTotals{}, true, nil
	}
	return f.usage, true, nil
}
func (f *fakeGoalHost) MutateTurnOwner(ctx context.Context, id string, change storage.DocumentMutation) error {
	_, _, err := f.docs.MutateDocument(ctx, id, change.Namespace, change.Key, "", change.Mutate, change.Event)
	return err
}
func (f *fakeGoalHost) DocumentStore() storage.DocumentStore { return f.docs }
func (f *fakeGoalHost) NotifySessionEvents(string)           { f.notified++ }
func (f *fakeGoalHost) IsSessionRunning(string) bool         { return false }
func (f *fakeGoalHost) QueuedTurns(context.Context, string) ([]storage.QueuedTurn, error) {
	return nil, nil
}
func (f *fakeGoalHost) SubmitTurn(ctx context.Context, id string, r core.TurnRequest, mode core.SubmissionMode) (core.TurnSubmission, error) {
	if f.beforeSubmit != nil {
		if err := f.beforeSubmit(mode); err != nil {
			return core.TurnSubmission{}, err
		}
	}
	change := r.Document
	_, _, err := f.docs.MutateDocument(ctx, id, change.Namespace, change.Key, "", change.Mutate, change.Event)
	if err == nil {
		f.NotifySessionEvents(id)
	}
	return core.TurnSubmission{}, err
}
func (f *fakeGoalHost) PermissionMode() core.PermissionMode      { return core.PermissionWorkspace }
func (f *fakeGoalHost) PermissionProvider() permissions.Provider { return permissions.Default{} }
func (f *fakeGoalHost) OpenSessionRuntimeReadOnly(context.Context, string) (*core.SessionRuntime, error) {
	return nil, nil
}

func TestManagerLifecycle(t *testing.T) {
	host := &fakeGoalHost{docs: storageMemory.NewSessionStore()}
	mgr := NewManager(host)
	ctx := context.Background()

	budget := int64(5000)
	g, err := mgr.Create(ctx, "s1", CreateOptions{Objective: "ship microkernel", TokenBudget: &budget})
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != StatusActive || g.Revision != 1 || g.TokenBudget == nil || *g.TokenBudget != 5000 {
		t.Fatalf("unexpected goal: %+v", g)
	}

	paused, err := mgr.Pause(ctx, "s1")
	if err != nil || paused.Status != StatusPaused {
		t.Fatalf("Pause = %+v, %v", paused, err)
	}
	resumed, err := mgr.Resume(ctx, "s1")
	if err != nil || resumed.Status != StatusActive {
		t.Fatalf("Resume = %+v, %v", resumed, err)
	}

	raw, _ := json.Marshal(EventPayload{Goal: resumed, GoalID: resumed.ID, Revision: resumed.Revision})
	decoded, evType, ok := DecodeEvent(ExtensionName, EventUpdated, raw)
	if !ok || evType != EventUpdated || decoded.Goal == nil || decoded.Goal.ID != resumed.ID {
		t.Fatalf("DecodeEvent = (%+v, %q, %v)", decoded, evType, ok)
	}

	if err := mgr.Clear(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.Get(ctx, "s1"); err != nil || got != nil {
		t.Fatalf("Get after Clear = (%+v, %v)", got, err)
	}
	retired, err := mgr.store.load(ctx, "s1")
	if err != nil || retired == nil || retired.ID != g.ID || retired.Status != statusCleared || retired.Objective != "" {
		t.Fatal("missing retired activation", err)
	}
	if err := mgr.Clear(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if next, err := mgr.Create(ctx, "s1", CreateOptions{Objective: "another task"}); err != nil || next.ID == retired.ID {
		t.Fatal("could not replace retired activation", err)
	}
	if host.notified < 4 {
		t.Fatalf("expected event notifications on mutations, got %d", host.notified)
	}
}

func TestBlockedGoalPreparedAtCompletion(t *testing.T) {
	ctx := t.Context()
	mgr := NewManager(&fakeGoalHost{docs: storageMemory.NewSessionStore()})
	if _, err := mgr.Create(ctx, "s", CreateOptions{Objective: "verify"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Store().Mutate(ctx, "s", "", func(g *Goal) (*Goal, error) {
		g.EmptyTurns = maxGoalEmptyTurns - 1
		g.Revision++
		return g, nil
	}); err != nil {
		t.Fatal(err)
	}
	change := prepareCompletion(t, mgr, "s", true)
	if change.FollowUp != nil {
		t.Fatal("queued a blocked goal")
	}
	if err := commitGoal(t, mgr, "s", change.Document); err != nil {
		t.Fatal(err)
	}
	goal, err := mgr.Store().Get(ctx, "s")
	if err != nil || goal == nil || goal.Status != StatusBlocked {
		t.Fatal(goal, err)
	}
}

func prepareCompletion(t *testing.T, m *Manager, id string, owned bool) *core.CompletionChange {
	t.Helper()
	g, err := m.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	change, err := m.CompleteTurn(t.Context(), core.CompletionInput{SessionID: id, ExecutionID: "e", Status: core.TaskCompleted, PermissionMode: core.PermissionWorkspace, Extensions: referenceState(id, g, owned)}, true)
	if err != nil || change == nil {
		t.Fatal(change, err)
	}
	return change
}

func commitGoal(t *testing.T, m *Manager, id string, d storage.DocumentMutation) error {
	t.Helper()
	_, _, err := m.Store().docStore().MutateDocument(t.Context(), id, d.Namespace, d.Key, "", d.Mutate, d.Event)
	return err
}

func TestGoalAdmissionFailures(t *testing.T) {
	ctx := t.Context()
	reject := func(core.SubmissionMode) error { return core.ErrTaskPaused }
	host := &fakeGoalHost{docs: storageMemory.NewSessionStore(), beforeSubmit: reject}
	m := NewManager(host)
	if _, err := m.Create(ctx, "s", CreateOptions{Objective: "test"}); !errors.Is(err, core.ErrTaskPaused) {
		t.Fatal(err)
	}
	if g, err := m.Get(ctx, "s"); err != nil || g != nil {
		t.Fatal("failed create changed goal", g, err)
	}
	host.beforeSubmit = nil
	if _, err := m.Create(ctx, "s", CreateOptions{Objective: "test"}); err != nil {
		t.Fatal(err)
	}
	paused, err := m.Pause(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	host.beforeSubmit = reject
	if _, err := m.Resume(ctx, "s"); !errors.Is(err, core.ErrTaskPaused) {
		t.Fatal(err)
	}
	if g, err := m.Get(ctx, "s"); err != nil || g.Status != StatusPaused || g.Revision != paused.Revision {
		t.Fatal("failed resume changed goal", g, err)
	}
	host.beforeSubmit = nil
	if _, err := m.Resume(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	change := prepareCompletion(t, m, "s", true)
	if change.FollowUp == nil || change.Rejected == nil {
		t.Fatal("missing continuation")
	}
	if err := commitGoal(t, m, "s", *change.Rejected); err != nil {
		t.Fatal(err)
	}
	if g, err := m.Get(ctx, "s"); err != nil || g.Status != StatusBlocked || g.StopReason == "" {
		t.Fatal("rejected follow-up left goal active", g, err)
	}
}

func TestContinuationCannotOverwriteConcurrentGoalChange(t *testing.T) {
	for _, action := range []string{"pause", "clear", "resume"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			host := &fakeGoalHost{docs: storageMemory.NewSessionStore()}
			observer, controller := NewManager(host), NewManager(host)
			if _, err := controller.Create(ctx, "s", CreateOptions{Objective: "test"}); err != nil {
				t.Fatal(err)
			}
			original, err := controller.Get(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			state := referenceState("s", original, true)
			change := prepareCompletion(t, observer, "s", true)
			if action == "clear" {
				if err := controller.Clear(ctx, "s"); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := controller.Pause(ctx, "s"); err != nil {
					t.Fatal(err)
				}
				if action == "resume" {
					if _, err := controller.Resume(ctx, "s"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := commitGoal(t, observer, "s", change.Document); !errors.Is(err, storage.ErrDocumentConflict) {
				t.Fatal("stale continuation accepted", err)
			}
			retried, err := observer.CompleteTurn(ctx, core.CompletionInput{SessionID: "s", ExecutionID: "e", Status: core.TaskCompleted, Extensions: state}, true)
			if err != nil || retried != nil {
				t.Fatalf("retry applied old completion after %s: %+v, %v", action, retried, err)
			}
			current, err := controller.Get(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			if action == "clear" {
				if current != nil {
					t.Fatal("cleared goal resurrected")
				}
				return
			}
			want := StatusPaused
			if action == "resume" {
				want = StatusActive
			}
			if current == nil || current.Status != want || current.EmptyTurns != 0 {
				t.Fatal("stale continuation changed goal", current)
			}
		})
	}
}

func TestConcurrentBudgetEditReevaluatesCurrentActivation(t *testing.T) {
	ctx := t.Context()
	host := &fakeGoalHost{docs: storageMemory.NewSessionStore(), usage: core.UsageTotals{ExecutionID: "e", Total: 50, Cached: 10}}
	m := NewManager(host)
	g, err := m.Create(ctx, "s", CreateOptions{Objective: "test"})
	if err != nil {
		t.Fatal(err)
	}
	input := core.CompletionInput{SessionID: "s", ExecutionID: "e", Status: core.TaskCompleted, Extensions: referenceState("s", g, true)}
	initial, err := m.CompleteTurn(ctx, input, true)
	if err != nil || initial.FollowUp == nil {
		t.Fatal(initial, err)
	}
	cap := int64(40)
	if _, err := m.SetBudget(ctx, "s", &cap); err != nil {
		t.Fatal(err)
	}
	if err := commitGoal(t, m, "s", initial.Document); !errors.Is(err, storage.ErrDocumentConflict) {
		t.Fatal(err)
	}
	current, err := m.CompleteTurn(ctx, input, true)
	if err != nil || current == nil || current.FollowUp != nil {
		t.Fatal(current, err)
	}
	if err := commitGoal(t, m, "s", current.Document); err != nil {
		t.Fatal(err)
	}
	final, err := m.Get(ctx, "s")
	if err != nil || final.Status != StatusBudgetLimited || final.TokensUsed != 40 || final.CachedTokens != 10 {
		t.Fatal(final, err)
	}
}
