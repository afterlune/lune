package goals

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
)

type fakeGoalHost struct {
	docs         storage.DocumentStore
	notified     int
	beforeSubmit func(core.SubmissionMode) error
}

func (f *fakeGoalHost) GetSession(_ context.Context, id string) (core.Session, error) {
	return core.Session{ID: id}, nil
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
func (f *fakeGoalHost) OpenSessionRuntime(context.Context, string) (*core.SessionRuntime, error) {
	return nil, nil
}

func TestManagerLifecycleAndTurnObserver(t *testing.T) {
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

	mgr.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnStarted, SessionID: "s1", ExecutionID: "exec-1"})
	id, rev := mgr.ActiveRef("exec-1")
	if id != g.ID || rev != g.Revision {
		t.Fatalf("ActiveRef = (%q, %d), want (%q, %d)", id, rev, g.ID, g.Revision)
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

	mgr.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnFinished, SessionID: "s1", ExecutionID: "exec-1"})
	if id, _ := mgr.ActiveRef("exec-1"); id != "" {
		t.Fatalf("expected active ref cleared after TurnFinished, got %q", id)
	}

	if err := mgr.Clear(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if got, err := mgr.Get(ctx, "s1"); err != nil || got != nil {
		t.Fatalf("Get after Clear = (%+v, %v)", got, err)
	}
	if host.notified < 4 {
		t.Fatalf("expected event notifications on mutations, got %d", host.notified)
	}
}

func TestBlockedGoalVisibleWhenTurnObserverReturns(t *testing.T) {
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
	mgr.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnStarted, SessionID: "s", ExecutionID: "e"})
	mgr.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnFinished, SessionID: "s", ExecutionID: "e", Status: string(core.TaskCompleted)})
	goal, err := mgr.Store().Get(ctx, "s")
	if err != nil || goal == nil || goal.Status != StatusBlocked {
		t.Fatalf("goal after final empty turn: %+v, %v", goal, err)
	}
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
	host.beforeSubmit = reject
	m.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnStarted, SessionID: "s", ExecutionID: "e"})
	m.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnFinished, SessionID: "s", ExecutionID: "e", Status: string(core.TaskCompleted)})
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
			observer.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnStarted, SessionID: "s", ExecutionID: "e"})
			// Interleave a second manager just before the continuation transaction.
			changed := false
			host.beforeSubmit = func(mode core.SubmissionMode) error {
				if mode != core.QueueInput {
					return nil
				}
				changed = true
				if action == "clear" {
					return controller.Clear(ctx, "s")
				}
				if _, err := controller.Pause(ctx, "s"); err != nil {
					t.Fatal(err)
				}
				if action == "resume" {
					if _, err := controller.Resume(ctx, "s"); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			observer.OnTurnEvent(ctx, ext.TurnLifecycleEvent{Kind: ext.TurnFinished, SessionID: "s", ExecutionID: "e", Status: string(core.TaskCompleted)})
			current, err := controller.Get(ctx, "s")
			if !changed || err != nil {
				t.Fatal("did not reach admission", err)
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
