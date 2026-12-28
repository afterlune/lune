package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/ext"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
)

type observerFunc func(context.Context, ext.TurnLifecycleEvent)

func (f observerFunc) OnTurnEvent(ctx context.Context, event ext.TurnLifecycleEvent) { f(ctx, event) }

type failingCommitStore struct {
	storage.SessionStore
	failComplete atomic.Bool
	failErr      error
}

func (f *failingCommitStore) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	if f.failComplete.Load() {
		return 0, f.failErr
	}
	return f.SessionStore.CompleteQueuedTurn(ctx, turn)
}

type queueFailureProvider struct {
	respond func(context.Context, int, publicmodel.ModelRequest) (*publicmodel.ModelResponse, error)
}

func (p *queueFailureProvider) Name() string { return "host" }

func (p *queueFailureProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.respond(ctx, 1, req)
}

func (p *queueFailureProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	resp, err := p.respond(ctx, 1, req)
	if err == nil && emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, err
}

func TestFailedOutcomeCommitStopsDrainUntilSessionReopens(t *testing.T) {
	base := storageMemory.NewSessionStore()
	fs := &failingCommitStore{SessionStore: base, failErr: errors.New("storage failure")}
	fs.failComplete.Store(true)

	p := &queueFailureProvider{respond: func(context.Context, int, publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
		return hostTextResponse("committed after storage recovers"), nil
	}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := runtimeTestConfig(workspace, stateDir, p)
	cfg.SessionStore = fs
	var notified atomic.Int32
	cfg.TurnObservers = []ext.TurnObserver{observerFunc(func(ctx context.Context, e ext.TurnLifecycleEvent) {
		if e.Kind != ext.TurnFinished {
			return
		}
		stored, found, err := base.TurnResult(ctx, e.SessionID, e.ExecutionID)
		if err != nil || !found || stored.Status != e.Status {
			t.Errorf("observer preceded commit: event=%v receipt=%v err=%v", e, found, err)
		}
		notified.Add(1)
	})}
	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())

	saved, err := client.CreateSession(t.Context(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())

	input, _ := NewTaskInput("execute only once")
	sub, err := rt.SubmitTurn(t.Context(), TurnRequest{Input: input}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, waitErr := rt.WaitTurn(ctx, sub.ExecutionID)
	if waitErr == nil || !strings.Contains(waitErr.Error(), "storage failure") {
		t.Fatalf("expected storage failure, got %v", waitErr)
	}

	view, err := rt.ControlView(t.Context())
	if err != nil || view.LastResult != nil || view.State.Task.Status != TaskQueued || view.State.Task.ExecutionID != sub.ExecutionID || client.IsSessionRunning(saved.ID) {
		t.Fatalf("expected recoverable queue without a live instance or receipt, got %+v %+v %v", view.State.Task, view.LastResult, err)
	}
	if notified.Load() != 0 {
		t.Fatal("uncommitted result reached observer")
	}
	fs.failComplete.Store(false)
	reopened, err := client.OpenSessionRuntime(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	client.scheduleQueueDrain(saved.ID)
	res, err := reopened.WaitTurn(t.Context(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn after recovery = %+v, %v", res, err)
	}
	if notified.Load() != 1 {
		t.Fatalf("got %d committed notifications after recovery", notified.Load())
	}
}

func TestAttemptReleasesResourcesOnSetupFailureBeforeReportingResult(t *testing.T) {
	store := storageMemory.NewSessionStore()
	defer store.Close()
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &queueFailureProvider{respond: func(context.Context, int, publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
		t.Error("model started after setup failure")
		return nil, errors.New("unexpected model request")
	}})
	cfg.SessionStore = store
	var order atomic.Int32
	open := func(ctx context.Context, id string) (func(context.Context) error, error) {
		i := order.Add(1)
		if i == 3 {
			return nil, errors.New("injected setup failure")
		}
		return func(cleanup context.Context) error {
			if cleanup.Err() != nil || order.Add(-1) != i {
				t.Error("scope released out of order or cancelled")
			}
			return nil
		}, nil
	}
	cfg.AttemptHooks = []ext.AttemptHook{open, open, open}
	observed := make(chan ext.TurnLifecycleEvent, 2)
	cfg.TurnObservers = []ext.TurnObserver{observerFunc(func(ctx context.Context, e ext.TurnLifecycleEvent) {
		if e.Kind == ext.TurnFinished {
			if order.Load() != 1 {
				t.Error("scope not yet released")
			}
			stored, found, err := store.TurnResult(ctx, e.SessionID, e.ExecutionID)
			if err != nil || !found || stored.Status != string(TaskFailed) {
				t.Errorf("uncommitted failure %v %v", stored, err)
			}
		}
		observed <- e
	})}
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	session, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := NewTaskInput("test")
	result, err := c.RunTask(t.Context(), TaskRequest{SessionID: session.ID, Input: input})
	if err == nil || !strings.Contains(err.Error(), "injected setup failure") {
		t.Fatalf("run=%v %v", result, err)
	}
	select {
	case e := <-observed:
		if e.Kind != ext.TurnFinished || e.Status != string(TaskFailed) {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("missing failure notification")
	}
}

func TestAttemptCleanupErrorPreservesCommittedResult(t *testing.T) {
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("done")}})
	fail := errors.New("failed cleanup")
	cfg.AttemptHooks = []ext.AttemptHook{func(context.Context, string) (func(context.Context) error, error) {
		return func(context.Context) error { return fail }, nil
	}}
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	sess, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := NewTaskInput("run")
	res, err := c.RunTask(t.Context(), TaskRequest{SessionID: sess.ID, Input: in})
	if !errors.Is(err, fail) || res.Status != TaskCompleted {
		t.Fatalf("RunTask status=%s error=%v", res.Status, err)
	}
	receipt, ok, err := c.TurnResult(t.Context(), sess.ID, res.ExecutionID)
	if err != nil || !ok || receipt.Status != string(TaskCompleted) {
		t.Fatal(receipt, err)
	}
}

func TestCleanupFailureStopsQueueAndReachesWaitTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	failure := errors.New("cannot release resources")
	var attempts atomic.Int32
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &queueFailureProvider{respond: func(context.Context, int, publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
		attempts.Add(1)
		return hostTextResponse("done"), nil
	}})
	cfg.AttemptHooks = []ext.AttemptHook{func(context.Context, string) (func(context.Context) error, error) {
		return func(ctx context.Context) error {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return failure
		}, nil
	}}
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	sess, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	a, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "first")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	b, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "second")}, QueueInput)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := rt.WaitTurn(ctx, a.ExecutionID); res.Status != TaskCompleted || !errors.Is(err, failure) {
		t.Fatal(res, err)
	}
	if _, err := rt.WaitTurn(ctx, b.ExecutionID); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if rows, err := c.QueuedTurns(ctx, sess.ID); err != nil || len(rows) != 1 || rows[0].ExecutionID != b.ExecutionID || attempts.Load() != 1 {
		t.Fatal(rows, err, attempts.Load())
	}
}

func TestShutdownReportsAttemptCleanupFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	failure := errors.New("failed to release shutdown resources")
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), &queueFailureProvider{respond: func(ctx context.Context, _ int, _ publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	cfg.AttemptHooks = []ext.AttemptHook{func(context.Context, string) (func(context.Context) error, error) {
		return func(context.Context) error { return failure }, nil
	}}
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	sess, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.SubmitTurn(ctx, sess.ID, TurnRequest{Input: mustSettingsTaskInput(t, "run")}, StartIfIdle); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := c.Shutdown(ctx); !errors.Is(err, failure) {
		t.Fatalf("shutdown error=%v", err)
	}
}

type inconsistentReceipts struct{ storage.TurnStore }

func (s inconsistentReceipts) RecoverySnapshot(ctx context.Context, id string) (storage.RecoverySnapshot, error) {
	v, err := s.TurnStore.RecoverySnapshot(ctx, id)
	v.Records = nil
	return v, err
}

func TestRecoveryFailureReleasesSynchronousWaiter(t *testing.T) {
	ctx := t.Context()
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.queue.store = inconsistentReceipts{c.queue.store}
	sub, waiter, err := c.submitTurn(ctx, s.ID, TurnRequest{Input: mustSettingsTaskInput(t, "hold")}, submitOptions{mode: StartIfIdle, wait: true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waiter:
		if err == nil || !strings.Contains(err.Error(), "integrity check failed") {
			t.Fatal("missing recovery error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("synchronous waiter stranded before claim")
	}
	q, ok, err := c.queue.store.QueuedTurnByExecutionID(ctx, s.ID, sub.ExecutionID)
	if err != nil || !ok || q.Status != storage.QueuedTurnQueued {
		t.Fatal("recovery changed the accepted turn", err)
	}
}
