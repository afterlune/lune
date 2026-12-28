package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
)

func TestTerminalReceiptSuppressesResidualWait(t *testing.T) {
	for _, status := range []TaskStatus{TaskCompleted, TaskFailed, TaskCancelled, TaskDiscarded} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			s := memory.NewSessionStore()
			defer s.Close()
			if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
				t.Fatal(err)
			}
			faults := &faultySessionStore{CheckpointStore: s}
			c := &Core{sessions: s, queue: sessionQueue{store: s}, documents: s, checkpoints: checkpointReader{Checkpoints: agentloop.Checkpoints{Store: faults}, results: s}}
			id := c.checkpoints.CheckpointID("s")
			var cp agentloop.Checkpoint
			cp.State.RunID = id
			cp.State.ExecutionID = "e"
			cp.Wait = agentloop.ExternalWaitContinuation
			cp.State.PendingExternalWait = &agentloop.PendingExternalWait{WaitID: "job"}
			if err := c.checkpoints.Create(ctx, cp); err != nil {
				t.Fatal(err)
			}
			event := json.RawMessage("{}")
			if _, _, err := s.EnqueueTurn(ctx, storage.QueuedTurn{SessionID: "s", QueueID: "q", ExecutionID: "e", Request: event}, event); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseQueuedTurn(ctx, storage.TurnPause{SessionID: "s", QueueID: "q", ExecutionID: "e", BudgetReason: "", Events: []json.RawMessage{event}, ModelFailure: nil}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{SessionID: "s", QueueID: "q", ExecutionID: "e", Status: string(status), Event: event}); err != nil {
				t.Fatal(err)
			}
			c.workspace = "w"
			// The transaction can finish before the worker releases its instance.
			c.tasks.start(TaskState{SessionID: "s", TaskID: "attempt", ExecutionID: "e", QueueID: "q", Status: TaskRunning}, nil)
			rt := &SessionRuntime{core: c, sessionID: "s"}
			checkIdle := func() {
				t.Helper()
				state, err := rt.State(ctx)
				if err != nil || state.Task.Status != TaskIdle || state.Task.ExecutionID != "" || state.Task.QueueID != "" {
					t.Fatalf("session after %s: %+v %v", status, state.Task, err)
				}
				list, err := c.ListSessionTaskSnapshots(ctx)
				if err != nil || len(list) != 1 || list[0].Status != TaskIdle || list[0].ExecutionID != "" || list[0].QueueCount != 0 {
					t.Fatalf("snapshot after %s: %+v %v", status, list, err)
				}
				if result, ok, err := rt.GetTurnResult(ctx, "e"); err != nil || !ok || result.Status != status {
					t.Fatalf("receipt: %s %v", result.Status, err)
				}
			}
			checkIdle()
			c.tasks = sessionRegistry{}
			checkIdle()
			before, err := s.LatestRuntimeEventCursor(ctx, "s")
			if err != nil {
				t.Fatal(err)
			}
			faults.cleanupFailures.Store(1)
			if err := c.reconcileQueuedTurns(ctx, "s", func(storage.QueuedTurn, runOutcome) { t.Fatal("repeated outcome notification") }); err == nil {
				t.Fatal("missed cleanup failure")
			}
			if _, ok, err := c.pendingState(ctx, "s"); err != nil || ok {
				t.Fatal("stale task is resumable", err)
			}
			if waits, err := c.checkpoints.PendingExternalWaits(ctx, "s"); err != nil || len(waits) != 0 {
				t.Fatal("stale wait visible", err)
			}
			if _, err := s.LoadCheckpoint(ctx, id); err != nil {
				t.Fatal("read reclaimed checkpoint", err)
			}
			for range 2 {
				if err := c.reconcileQueuedTurns(ctx, "s", func(storage.QueuedTurn, runOutcome) { t.Fatal("repeated outcome notification") }); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.LoadCheckpoint(ctx, id); !errors.Is(err, storage.ErrNotFound) {
				t.Fatal("checkpoint remains", err)
			}
			if after, err := s.LatestRuntimeEventCursor(ctx, "s"); err != nil || after != before {
				t.Fatal("duplicate terminal event", after, err)
			}
			cp.State.ExecutionID = "new"
			if err := c.checkpoints.Create(ctx, cp); err != nil {
				t.Fatal(err)
			}
			if err := c.cleanupTerminalRun(ctx, "s", "e"); !errors.Is(err, storage.ErrCheckpointConflict) {
				t.Fatal("accepted stale cleanup", err)
			}
			if state, ok, err := c.pendingState(ctx, "s"); err != nil || !ok || state.ExecutionID != "new" {
				t.Fatal("lost next task", err)
			}
		})
	}
}

type advanceOnDelete struct{ storage.CheckpointStore }

func (s advanceOnDelete) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	cp, err := s.LoadCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	cp.Revision++
	if err = s.SaveCheckpoint(ctx, cp, nil); err != nil {
		return err
	}
	return s.CheckpointStore.DeleteCheckpoint(ctx, id, execution, revision)
}

func TestTerminalCleanupUsesObservedRevision(t *testing.T) {
	ctx := t.Context()
	s := memory.NewSessionStore()
	defer s.Close()
	c := &Core{sessions: s, queue: sessionQueue{store: s}, documents: s, checkpoints: checkpointReader{Checkpoints: agentloop.Checkpoints{Store: advanceOnDelete{s}}, results: s}}
	id := c.checkpoints.CheckpointID("s")
	if err := s.Create(ctx, storage.Snapshot{ID: "s", Workspace: "w", Data: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCheckpoint(ctx, storage.Checkpoint{RunID: id, ExecutionID: "e", Revision: 1, Payload: json.RawMessage("{}")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteQueuedTurn(ctx, storage.TurnCompletion{SessionID: "s", RunID: id, ExecutionID: "e", Revision: 1, Status: "discarded", Event: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := c.cleanupTerminalRun(ctx, "s", "e"); !errors.Is(err, storage.ErrCheckpointConflict) {
		t.Fatal(err)
	}
	if cp, err := s.LoadCheckpoint(ctx, id); err != nil || cp.Revision != 2 {
		t.Fatal(cp.Revision, err)
	}
}

type blockedQueueRead struct {
	storage.TurnStore
	first           atomic.Bool
	reading, resume chan struct{}
}

func (s *blockedQueueRead) QueuedTurns(ctx context.Context, id string) ([]storage.QueuedTurn, error) {
	if s.first.CompareAndSwap(false, true) {
		close(s.reading)
		<-s.resume
	}
	return s.TurnStore.QueuedTurns(ctx, id)
}

func TestOpenRecoveryExcludesConcurrentClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := newProgrammaticCore(t, &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("ok")}})
		session, err := c.CreateSession(ctx, json.RawMessage("null"))
		if err != nil {
			t.Fatal(err)
		}
		s := &blockedQueueRead{TurnStore: c.queue.store, reading: make(chan struct{}), resume: make(chan struct{})}
		c.queue.store = s
		stored, _, err := c.prepareTurnRequest(ctx, session.ID, TurnRequest{Input: mustSettingsTaskInput(t, "hello")})
		if err != nil {
			t.Fatal(err)
		}
		request, err := json.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		q := storage.QueuedTurn{SessionID: session.ID, ExecutionID: "e", QueueID: "q", Request: request}
		if _, _, err = s.EnqueueTurn(ctx, q, json.RawMessage("{}")); err != nil {
			t.Fatal(err)
		}
		opened := make(chan error, 1)
		go func() {
			rt, err := c.openSessionRuntime(ctx, session.ID, openForResume)
			if err == nil {
				err = rt.Close(ctx)
			}
			opened <- err
		}()
		<-s.reading
		c.scheduleQueueDrain(session.ID)
		synctest.Wait()
		current, ok, err := s.QueuedTurnByExecutionID(ctx, session.ID, q.ExecutionID)
		close(s.resume)
		if err != nil || !ok || current.Status != storage.QueuedTurnQueued {
			t.Fatalf("claim during recovery: %s, %v", current.Status, err)
		}
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
		if err := c.queue.wait(ctx); err != nil {
			t.Fatal(err)
		}
		if result, ok, err := s.TurnResult(ctx, session.ID, q.ExecutionID); err != nil || !ok || result.Status != string(TaskCompleted) {
			t.Fatalf("result: %s, %v", result.Status, err)
		}
	})
}

func TestRecoveryWaiterSurvivesAttemptRelease(t *testing.T) {
	var tasks sessionOwner
	first, next := make(chan error, 1), make(chan error, 1)
	tasks.registerWaiter("e", first)
	if tasks.beginAttempt("e") != first {
		t.Fatal("missing initial waiter")
	}
	done := tasks.runDone("e")
	tasks.requestInterrupt("e")
	if !tasks.beginFinish("e") {
		t.Fatal("interrupt lost")
	}
	tasks.registerWaiter("e", next)
	tasks.releaseAttempt("e")
	select {
	case <-done:
	default:
		t.Fatal("previous attempt still live")
	}
	if tasks.interrupted("e") || tasks.finishing("e") || tasks.runDone("e") != nil || tasks.beginAttempt("e") != next {
		t.Fatal("recovery inherited attempt state or lost its waiter")
	}
	tasks.releaseAttempt("e")
	if tasks.runDone("e") != nil || len(tasks.takeAllWaiters()) != 0 {
		t.Fatal("attempt still registered")
	}
}

func TestWaitNotificationFailureCannotCommitAPartialPause(t *testing.T) {
	ctx := t.Context()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{})
	db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg.SessionStore = db.Session()
	cfg.LeaseGuard = db
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := storage.QueuedTurn{SessionID: s.ID, QueueID: "q", ExecutionID: "e", Request: json.RawMessage("{}")}
	if _, _, err := cfg.SessionStore.EnqueueTurn(ctx, q, json.RawMessage("{}")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.SessionStore.ClaimNextQueuedTurn(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`CREATE TRIGGER reject_wait BEFORE INSERT ON runtime_events
 WHEN instr(CAST(new.payload AS TEXT),'fixture-wait')>0 BEGIN SELECT RAISE(ABORT,'failed wait'); END`); err != nil {
		t.Fatal(err)
	}
	outcome := runOutcome{Status: TaskPaused, ExternalWaits: []ExternalWaitInfo{{ID: "fixture-wait", WaitID: "fixture-wait", PauseTurn: true}}}
	if err := c.commitRunOutcome(ctx, q, outcome); err == nil {
		t.Fatal("accepted partial notification failure")
	}
	snap, err := cfg.SessionStore.RecoverySnapshot(ctx, s.ID)
	if err != nil || len(snap.Records) != 2 || len(snap.Queue) != 1 || snap.Queue[0].Status != storage.QueuedTurnActive {
		t.Fatal("partial pause", err)
	}
	if _, ok, err := cfg.SessionStore.TurnResult(ctx, s.ID, "e"); err != nil || ok {
		t.Fatal("partial receipt", err)
	}
}

func TestRecoveryProjectionRequiresMatchingReceipts(t *testing.T) {
	snapshot := storage.RecoverySnapshot{
		Records:    []storage.ExecutionRecord{{Sequence: 1, ExecutionID: "turn", Status: "queued"}, {Sequence: 2, ExecutionID: "turn", Status: "completed"}},
		Projection: json.RawMessage("{}"),
	}
	for _, receipts := range []map[string]string{nil, {"turn": "cancelled"}, {"turn": "completed", "orphan": "completed"}} {
		snapshot.Terminal = receipts
		if err := verifyExecutionProjection(snapshot); err == nil {
			t.Fatal("accepted inconsistent receipts")
		}
	}
	snapshot.Terminal = map[string]string{"turn": "completed"}
	if err := verifyExecutionProjection(snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestSQLiteTurnPromotesCheckpointTail(t *testing.T) {
	ctx := t.Context()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("first"), hostTextResponse("second")}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	db, err := sqlite.Open(ctx, cfg.StateDir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg.SessionStore, cfg.LeaseGuard = db.Session(), db
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	items := make([]publicmodel.InputItem, 300)
	for i := range items {
		items[i] = publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("previous")}
	}
	history, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := c.CreateSession(ctx, history)
	if err != nil {
		t.Fatal(err)
	}
	// Fail if even the first full transcript page gets copied, or if the
	// receipt is inserted before the completed checkpoint is consumed.
	_, err = db.DB().Exec(`CREATE TRIGGER reject_prefix BEFORE INSERT ON history_pages
 WHEN NEW.owner LIKE 't:c:%' AND NEW.start=0 BEGIN SELECT RAISE(ABORT,'copied prefix'); END;
 CREATE TRIGGER reject_split BEFORE INSERT ON turn_results
 WHEN NEW.status='completed' AND EXISTS(SELECT 1 FROM execution_checkpoints WHERE execution_id=NEW.execution_id)
 BEGIN SELECT RAISE(ABORT,'split receipt'); END`)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	for i := 1; i <= 2; i++ {
		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "next")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		result, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || result.Status != TaskCompleted {
			t.Fatalf("turn %d: %v %v", i, result.Status, err)
		}
		got, err := c.GetSession(ctx, saved.ID)
		if err != nil {
			t.Fatal(err)
		}
		var full publicmodel.ResponseInput
		if err := json.Unmarshal(got.History, &full); err != nil || len(full.Items) != len(items)+i*2 || len(got.Origins) != 2*i {
			t.Fatalf("turn %d: items=%d origins=%d err=%v", i, len(full.Items), len(got.Origins), err)
		}
	}
}
