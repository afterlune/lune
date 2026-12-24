package goals

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
)

type fakeGoalHost struct {
	docs     storage.DocumentStore
	notified int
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
func (f *fakeGoalHost) SubmitTurn(context.Context, string, core.TurnRequest, core.SubmissionMode) (core.TurnSubmission, error) {
	return core.TurnSubmission{}, nil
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
