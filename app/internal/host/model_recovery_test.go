package core

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type faultHostProvider struct {
	inner         *scriptedHostProvider
	mu            sync.Mutex
	failAt        int
	requests      int
	failed        bool
	streamPartial bool
	retryAfter    time.Duration
}

func (*faultHostProvider) Name() string { return "host" }
func (p *faultHostProvider) CreateResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.respond(ctx, request, profile, nil)
}
func (p *faultHostProvider) StreamResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.respond(ctx, request, profile, emit)
}
func (p *faultHostProvider) respond(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	fail := false
	p.requests++
	fail = !p.failed && p.requests == p.failAt
	if fail {
		p.failed = true
	}
	p.mu.Unlock()
	if fail {
		if p.streamPartial && emit != nil {
			if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamToolStarted, ToolCall: &publicmodel.OutputFunctionCall{CallID: "incomplete-call", Name: "host_echo", Arguments: "{}"}}); err != nil {
				return nil, err
			}
		}
		return nil, &publicmodel.RequestError{Category: publicmodel.ErrorUnavailable, StatusCode: 503, Code: "overloaded_error", RequestID: "req_fault", RetryAfter: p.retryAfter, Cause: errors.New("secret request body")}
	}
	if emit != nil {
		return p.inner.StreamResponse(ctx, request, profile, emit)
	}
	return p.inner.CreateResponse(ctx, request, profile)
}

func TestModelRecoverySurvivesRestartAndDoesNotReplayTools(t *testing.T) {
	ctx := context.Background()
	hostTool := &hostEchoTool{}
	provider := &faultHostProvider{failAt: 3, retryAfter: 2 * time.Second, streamPartial: true, inner: &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("select-host", "select_tool_category", `{"category":"host"}`),
		hostToolCallResponse("finished-tool", "host_echo", `{}`),
		hostTextResponse("recovered result"), hostTextResponse("next queued result"),
	}}}
	config := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	config.Execution.ModelMaxAttempts = 1
	config.Tools = []publictool.Registration{{Tool: hostTool, Metadata: publictool.Metadata{Category: publictool.Category{Name: "host", Description: "Host tools"}, PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true}}}
	client, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(context.Background()) }()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: mustSettingsTaskInput(t, "use the host tool")})
	if !errors.Is(err, ErrTaskPaused) || result.ModelFailure == nil || result.ModelFailure.Attempts != 1 || !result.ModelFailure.StreamStarted {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	runtime, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, found, err := runtime.PendingModelRecovery(ctx)
	if err != nil || !found || pending.ExecutionID != result.ExecutionID {
		t.Fatalf("pending=%+v found=%v error=%v", pending, found, err)
	}
	if _, err := runtime.Recover(ctx); !errors.Is(err, ErrModelRetryNotReady) {
		t.Fatalf("early recovery=%v", err)
	}
	queued, err := runtime.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "next question")}, QueueInput)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	client, err = newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err = client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	paused, err := runtime.WaitTurn(ctx, result.ExecutionID)
	if err != nil || paused.Status != TaskPaused || paused.ModelFailure == nil || paused.ModelFailure.RetryNotBefore != result.ModelFailure.RetryNotBefore {
		t.Fatalf("restart result=%+v error=%v", paused, err)
	}
	requests, err := runtime.PendingRequests(ctx)
	if err != nil || len(requests) != 1 || requests[0].Kind != PendingModelRecoveryRequest {
		t.Fatalf("requests=%+v error=%v", requests, err)
	}
	if delay := time.Until(paused.ModelFailure.RetryNotBefore); delay > 0 {
		time.Sleep(delay + time.Millisecond)
	}
	for _, stale := range [][2]string{{pending.ExecutionID, "different"}, {"other", pending.CallID}, {pending.ExecutionID, ""}} {
		if err := runtime.RecoverPending(ctx, stale[0], stale[1], PermissionReadOnly); !errors.Is(err, storage.ErrCheckpointConflict) {
			t.Fatal("stale retry admitted", err)
		}
	}
	// The retry signal survives an interrupt before claim. The next
	// explicit retry must reuse it without submitting a second answer.
	if err = client.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	replies := client.replies
	lost := errors.New("lost acknowledgement")
	client.replies = lostResumeAck{replies, lost}
	if err = runtime.RecoverPending(ctx, pending.ExecutionID, pending.CallID, PermissionWorkspace); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	client.replies = replies
	if ok, err := runtime.Interrupt(ctx, result.ExecutionID); err != nil || !ok {
		t.Fatal("interrupt", err)
	}
	completed, err := client.ResumeTask(ctx, saved.ID)
	if err != nil || completed.Status != TaskCompleted || completed.ExecutionID != result.ExecutionID || completed.ModelFailure != nil {
		t.Fatalf("completed=%+v error=%v", completed, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	next, err := runtime.WaitTurn(waitCtx, queued.ExecutionID)
	if err != nil || next.Status != TaskCompleted {
		t.Fatalf("queued=%+v error=%v", next, err)
	}
	hostTool.mu.Lock()
	calls := hostTool.calls
	hostTool.mu.Unlock()
	if calls != 1 {
		t.Fatalf("completed/incomplete tools executed %d times", calls)
	}
	events, err := client.events.RuntimeEventsAfter(ctx, saved.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	var required, resumed bool
	for _, stored := range events {
		if strings.Contains(string(stored.Payload), "secret request body") || strings.Contains(string(stored.Payload), "incomplete-call") {
			t.Fatal("sensitive payload persisted")
		}
		var event Event
		if err := json.Unmarshal(stored.Payload, &event); err != nil {
			t.Fatal(err)
		}
		if event.Kind == EventTaskStarted && event.ExecutionID == result.ExecutionID {
			ids = append(ids, event.TaskID)
		}
		required = required || event.Kind == EventModelRecoveryRequired
		resumed = resumed || event.Kind == EventModelRecoveryResumed
	}
	if len(ids) != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("recovery task IDs: %v", ids)
	}
	if !required || !resumed {
		t.Fatalf("required=%v resumed=%v", required, resumed)
	}
}

func TestModelMaxAttemptsSettings(t *testing.T) {
	if err := validateExecutionOptions(ExecutionOptions{ModelMaxAttempts: -1}); err == nil {
		t.Fatal("negative attempts accepted")
	}
	if err := validateExecutionOptions(ExecutionOptions{TokenBudget: -1}); err == nil {
		t.Fatal("negative token budget accepted")
	}
	defaults := ExecutionOptions{ModelMaxAttempts: 5, TokenBudget: 500}
	if got := mergeExecutionOptions(defaults, ExecutionOptions{}); got.ModelMaxAttempts != 5 {
		t.Fatal(got)
	}
	if got := mergeExecutionOptions(defaults, ExecutionOptions{ModelMaxAttempts: 1, TokenBudget: 1000}); got.ModelMaxAttempts != 1 || got.TokenBudget != 1000 {
		t.Fatal(got)
	}
	if got := mergeExecutionOptions(defaults, ExecutionOptions{}); got.TokenBudget != 500 {
		t.Fatalf("host token budget default = %d, want 500", got.TokenBudget)
	}
}

func TestAutomaticModelRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	provider := &faultHostProvider{failAt: 1, streamPartial: true, inner: &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("recovered"), hostTextResponse("next")}}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.DurableRecovery = true
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "recover")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := rt.ControlView(ctx)
	if err != nil || !v.State.Task.Retrying {
		t.Fatalf("no retry: %+v %v", v.State, err)
	}
	if _, ok, err := rt.GetTurnResult(ctx, sub.ExecutionID); ok || err != nil {
		t.Fatal("early receipt", err)
	}
	next, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "next")}, QueueInput)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{sub.ExecutionID, next.ExecutionID} {
		res, ok, err := rt.GetTurnResult(ctx, id)
		if err != nil || !ok || res.Status != TaskCompleted {
			t.Fatalf("turn %s %+v %v", id, res, err)
		}
	}
}

func TestRetrySQLiteRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	provider := &faultHostProvider{failAt: 1, streamPartial: true, inner: &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("done")}}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.DurableRecovery = true
	open := func() (*Core, func()) {
		db, err := session.Open(filepath.Join(cfg.StateDir, "sessions.db"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.SessionStore = db
		c, err := newTestCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return c, func() {
			if err := c.Close(ctx); err != nil {
				t.Fatal(err)
			}
			db.Close()
		}
	}
	c, closeHost := open()
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := c.SubmitTurn(ctx, s.ID, TurnRequest{Input: mustSettingsTaskInput(t, "restart")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	closeHost()
	c, closeHost = open()
	defer closeHost()
	snapshots, err := c.ListSessionTaskSnapshots(ctx)
	if err != nil || len(snapshots) != 1 || !snapshots[0].Retrying {
		t.Fatalf("missing retry after restart %+v %v", snapshots, err)
	}
	if err = c.RestorePendingWork(ctx); err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	res, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("restarted result=%+v error=%v", res, err)
	}
}

func TestPauseAutomaticRetry(t *testing.T) {
	ctx := t.Context()
	provider := &faultHostProvider{failAt: 1, streamPartial: true, retryAfter: time.Hour}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.DurableRecovery = true
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "wait")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = rt.Recover(ctx); !errors.Is(err, ErrModelRetryNotReady) {
		t.Fatal("ignored server cooldown", err)
	}
	if err = rt.PauseRecovery(ctx, sub.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = c.recoverSession(ctx, s.ID, recoveryOptions{automatic: true}); err == nil {
		t.Fatal("stale wakeup")
	}
	idleCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := c.WaitForIdle(idleCtx); err != nil {
		t.Fatalf("manual pause should let host exit: %v", err)
	}
	v, err := rt.ControlView(ctx)
	if err != nil || v.State.Task.Retrying || len(v.Pending) != 1 || v.Pending[0].ModelRecovery.Failure.Automatic {
		t.Fatalf("%+v %v", v, err)
	}
	if ok, err := rt.DiscardPaused(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestConcurrentManualRetryAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider := &faultHostProvider{failAt: 1, streamPartial: true, inner: &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("ready")}}}
	cfg := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	cfg.DurableRecovery = true
	c, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	s, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "retry once")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := rt.PendingModelRecovery(ctx)
	if err != nil || !ok || !rec.Failure.Automatic {
		t.Fatal("not scheduled", err)
	}
	if _, err := rt.RetryModel(ctx, sub.ExecutionID, "stale", "persistent", PermissionReadOnly); !errors.Is(err, storage.ErrCheckpointConflict) {
		t.Fatal("accepted stale retry", err)
	}
	var wg sync.WaitGroup
	var successes int
	var mu sync.Mutex
	for range 4 {
		wg.Go(func() {
			if _, err := rt.RetryModel(ctx, sub.ExecutionID, rec.CallID, "safe", PermissionReadOnly); err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	res, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted || successes != 1 {
		t.Fatalf("successes=%d status=%v err=%v", successes, res.Status, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.requests != 2 {
		t.Fatalf("requests=%d", provider.requests)
	}
}
