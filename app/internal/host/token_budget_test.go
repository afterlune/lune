package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type executionBudgetProvider struct {
	mu                           sync.Mutex
	calls                        map[string]int
	seen                         []publicmodel.ModelRequest
	incompleteFirstModelResponse bool
}

func (p *executionBudgetProvider) Name() string { return "host" }

func (p *executionBudgetProvider) CreateResponse(_ context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	if p.calls == nil {
		p.calls = make(map[string]int)
	}
	p.calls["model"]++
	p.seen = append(p.seen, request)
	callNumber := p.calls["model"]
	p.mu.Unlock()

	var response *publicmodel.ModelResponse
	if p.incompleteFirstModelResponse && callNumber == 1 && request.MaxOutputTokens != nil && *request.MaxOutputTokens < profile.MaxOutputTokens {
		input := modelruntime.EstimateInputTokens(request)
		return &publicmodel.ModelResponse{
			Status: "incomplete", IncompleteDetails: &publicmodel.IncompleteDetails{Reason: "max_output_tokens"},
			Usage: publicmodel.ResponseUsage{InputTokens: input, OutputTokens: 1, TotalTokens: input + 1},
		}, nil
	}
	if callNumber == 1 {
		response = hostToolCallResponse("budget-select", "select_tool_category", `{"category":"files"}`)
		input := modelruntime.EstimateInputTokens(request)
		response.Usage = publicmodel.ResponseUsage{InputTokens: input, OutputTokens: 100_000 - input, TotalTokens: 100_000}
	} else {
		response = hostTextResponse("The requested task is complete.")
	}
	if response.Usage.TotalTokens == 0 {
		input := modelruntime.EstimateInputTokens(request)
		response.Usage = publicmodel.ResponseUsage{InputTokens: input, OutputTokens: 10, TotalTokens: input + 10}
	}
	return response, nil
}

func (p *executionBudgetProvider) StreamResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.CreateResponse(ctx, request, profile)
}

func TestCompactionBudgetPauseSurvivesRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostTextResponse("prior work"), hostTextResponse("continued"),
	}}
	config := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	config.ModelRetryPolicy = &scriptedRetryPolicy{decide: func(ModelRetryInput) ModelRetryDecision {
		t.Error("local budget denial sent to the provider retry policy")
		return ModelRetryDecision{Action: ModelRetryFail}
	}}
	open := func() *Core {
		t.Helper()
		c, err := newTestCore(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	client := open()
	history := publicmodel.NewResponseInputItems(
		publicmodel.InputMessage{Role: publicmodel.RoleUser, Content: publicmodel.NewMessageText("prior task")},
		publicmodel.InputMessage{Role: publicmodel.RoleAssistant, Content: publicmodel.NewMessageText(strings.Repeat("prior result ", 1100))},
	)
	session, err := client.CreateSession(ctx, mustJSON(t, history))
	if err != nil {
		t.Fatal(err)
	}
	window, reserve := int64(8192), int64(1024)
	if err := client.SetSessionSettings(ctx, session.ID, SessionSettings{ContextWindow: &window, ReserveOutputTokens: &reserve, AutoCompact: boolPointer(true), AutoCompactThreshold: float64Pointer(0.4)}); err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("finish the pending request")
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, session.ID)
	paused, err := client.RunTask(ctx, TaskRequest{SessionID: session.ID, Input: input, Execution: ExecutionOptions{TokenBudget: 1}})
	if !errors.Is(err, ErrTaskPaused) || paused.Status != TaskPaused || paused.BudgetReason != BudgetMaxTokens || paused.ExecutionID == "" {
		t.Fatalf("unfunded summary: status=%s budget=%s error=%v", paused.Status, paused.BudgetReason, err)
	}
	for {
		select {
		case e, ok := <-events:
			if !ok || e.Kind == EventTaskFinished {
				t.Fatal("missing budget denial event")
			}
			if e.Kind != EventContextCompaction || e.Compaction == nil || e.Compaction.Stage != "failed" {
				continue
			}
			if e.Compaction.FailureReason != modelruntime.ErrTokenBudgetExceeded.Error() {
				t.Fatal("budget denial lost in compaction event")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		break
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}
	client = open()
	still, err := client.ResumeTask(ctx, session.ID, ExecutionOptions{TokenBudget: 1})
	if !errors.Is(err, ErrTaskPaused) || still.ExecutionID != paused.ExecutionID || still.BudgetReason != BudgetMaxTokens || provider.requests != 0 {
		t.Fatal("unfunded recovery lost the pending execution or dispatched the summary")
	}
	done, err := client.ResumeTask(ctx, session.ID, ExecutionOptions{TokenBudget: 30000})
	if err != nil || done.Status != TaskCompleted || done.ExecutionID != paused.ExecutionID {
		t.Fatalf("funded recovery: status=%s error=%v", done.Status, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.requests != 2 || !strings.Contains(string(mustJSON(t, provider.seenRequests[0].Input)), "prior result") {
		t.Fatalf("expected one summary of the preserved history and one main request, got %d requests", provider.requests)
	}
	main := string(mustJSON(t, provider.seenRequests[1].Input))
	if !strings.Contains(main, "prior work") || strings.Count(main, "finish the pending request") != 1 {
		t.Fatal("lost the summary or duplicated the pending instruction")
	}
}

func TestExecutionTokenBudgetPersistsAcrossPauseAndRecovery(t *testing.T) {
	provider := &executionBudgetProvider{}
	stateDir := t.TempDir()
	config := runtimeTestConfig(t.TempDir(), stateDir, provider)
	config.ModelConfig.Profiles["host"] = publicmodel.ModelProfile{Provider: "host", Model: "test-model", MaxOutputTokens: 2048}
	client, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("implement the current request")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: input, Execution: ExecutionOptions{TokenBudget: 50_000}})
	if !errors.Is(err, ErrTaskPaused) || paused.Status != TaskPaused || paused.BudgetReason != BudgetMaxTokens {
		t.Fatalf("initial result = %#v, error=%v; want token budget pause", paused, err)
	}
	if paused.ExecutionID == "" {
		t.Fatal("paused task has no execution id")
	}
	provider.mu.Lock()
	initialCalls := provider.calls["model"] + provider.calls["memory"]
	provider.mu.Unlock()
	if initialCalls != 1 {
		t.Fatalf("model calls before first pause = %d, want one completed task-tool call", initialCalls)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("close before recovery: %v", err)
	}
	client, err = newTestCore(config)
	if err != nil {
		t.Fatalf("reopen Core before recovery: %v", err)
	}

	stillPaused, err := client.ResumeTask(ctx, saved.ID, ExecutionOptions{TokenBudget: 100_010})
	if !errors.Is(err, ErrTaskPaused) || stillPaused.Status != TaskPaused || stillPaused.BudgetReason != BudgetMaxTokens || stillPaused.ExecutionID != paused.ExecutionID {
		t.Fatalf("resume below spent usage = %#v, error=%v; want same execution paused", stillPaused, err)
	}
	provider.mu.Lock()
	if provider.calls["model"] != 1 {
		provider.mu.Unlock()
		t.Fatalf("recovery repeated completed work or called with exhausted budget: calls=%v", provider.calls)
	}
	provider.mu.Unlock()

	completed, err := client.ResumeTask(ctx, saved.ID, ExecutionOptions{TokenBudget: 200_000})
	if err != nil || completed.Status != TaskCompleted || completed.ExecutionID != paused.ExecutionID {
		t.Fatalf("raised-budget result = %#v, error=%v", completed, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.calls["model"] != 2 {
		t.Fatalf("execution model calls = %v; want two lead requests", provider.calls)
	}
	for _, request := range provider.seen {
		if request.MaxOutputTokens == nil || *request.MaxOutputTokens != 2048 {
			t.Fatalf("model request output cap = %v, want configured profile cap", request.MaxOutputTokens)
		}
	}
	if _, ok, err := client.budgets.ReserveExecutionTokens(ctx, paused.ExecutionID, 1, 1); !errors.Is(err, storage.ErrNotFound) || ok {
		t.Fatalf("terminal execution retained budget limit: ok=%v err=%v", ok, err)
	}
}

func TestForkPausedTaskStartsWithFreshTokenBudget(t *testing.T) {
	provider := &executionBudgetProvider{}
	stateDir := t.TempDir()
	config := runtimeTestConfig(t.TempDir(), stateDir, provider)
	config.ModelConfig.Profiles["host"] = publicmodel.ModelProfile{Provider: "host", Model: "test-model", MaxOutputTokens: 2048}
	client, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	source, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("implement the current request")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := client.RunTask(ctx, TaskRequest{SessionID: source.ID, Input: input, Execution: ExecutionOptions{TokenBudget: 50_000}})
	if !errors.Is(err, ErrTaskPaused) || paused.Status != TaskPaused || paused.BudgetReason != BudgetMaxTokens {
		t.Fatalf("source result = %#v, error=%v; want token budget pause", paused, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		client.mu.RLock()
		draining := client.tasks.isDraining(source.ID)
		client.mu.RUnlock()
		if !draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue drain did not finish after the task paused")
		}
		time.Sleep(time.Millisecond)
	}
	forked, err := client.ForkPausedTask(ctx, source.ID)
	if err != nil {
		t.Fatalf("ForkPausedTask: %v", err)
	}
	completed, err := client.ResumeTask(ctx, forked.ID)
	if err != nil || completed.Status != TaskCompleted || completed.ExecutionID == paused.ExecutionID {
		t.Fatalf("fork result = %#v, error=%v; want completed fresh execution", completed, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.calls["model"] != 2 {
		t.Fatalf("fork repeated completed work or exhausted inherited usage: calls=%v", provider.calls)
	}
}

func TestDiscardPausedTaskClearsTokenBudget(t *testing.T) {
	provider := &scriptedHostProvider{}
	stateDir := t.TempDir()
	client, err := newTestCore(runtimeTestConfig(t.TempDir(), stateDir, provider))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("answer the current request")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: input, Execution: ExecutionOptions{TokenBudget: 1}})
	if !errors.Is(err, ErrTaskPaused) || paused.Status != TaskPaused || paused.BudgetReason != BudgetMaxTokens {
		t.Fatalf("paused result = %#v, error=%v", paused, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		client.mu.RLock()
		draining := client.tasks.isDraining(saved.ID)
		client.mu.RUnlock()
		if !draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue drain did not finish after the task paused")
		}
		time.Sleep(time.Millisecond)
	}
	runtime, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if discarded, err := runtime.DiscardPaused(ctx); err != nil || !discarded {
		t.Fatalf("DiscardPaused = %v, error=%v", discarded, err)
	}
	if _, ok, err := client.budgets.ReserveExecutionTokens(ctx, paused.ExecutionID, 1, 1); !errors.Is(err, storage.ErrNotFound) || ok {
		t.Fatalf("discarded task retained budget limit: ok=%v err=%v", ok, err)
	}
}

func TestBudgetCappedIncompleteResponsePausesTask(t *testing.T) {
	provider := &executionBudgetProvider{incompleteFirstModelResponse: true}
	config := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	config.ModelConfig.Profiles["host"] = publicmodel.ModelProfile{Provider: "host", Model: "test-model", MaxOutputTokens: 50_000}
	client, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer client.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("plan the current request")
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: input, Execution: ExecutionOptions{TokenBudget: 10_000}})
	if !errors.Is(err, ErrTaskPaused) || result.Status != TaskPaused || result.BudgetReason != BudgetMaxTokens {
		t.Fatalf("incomplete response result = %#v, error=%v; want token budget pause", result, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.calls["model"] != 1 || provider.calls["memory"] != 0 {
		t.Fatalf("incomplete model call advanced the task: %v", provider.calls)
	}
	request := provider.seen[0]
	if request.MaxOutputTokens == nil || *request.MaxOutputTokens >= 50_000 {
		t.Fatalf("first request was not output-capped by the remaining budget: %v", request.MaxOutputTokens)
	}
}

type concurrentBudgetRequester struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (r *concurrentBudgetRequester) CreateResponse(ctx context.Context, _ publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
	r.calls.Add(1)
	r.entered <- struct{}{}
	select {
	case <-r.release:
		return &publicmodel.ModelResponse{Status: "completed", Usage: publicmodel.ResponseUsage{TotalTokens: 5}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestConcurrentAgentsShareExecutionTokenReservations(t *testing.T) {
	store := storageMemory.NewSessionStore()
	var err error
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := publicmodel.ModelRequest{Input: publicmodel.NewResponseInputText("independent branch request")}
	limit := modelruntime.EstimateInputTokens(request) + 50
	if err := store.SetExecutionTokenBudget(context.Background(), "session", "execution", limit); err != nil {
		t.Fatal(err)
	}
	inner := &concurrentBudgetRequester{entered: make(chan struct{}, 2), release: make(chan struct{})}
	requester := &usageTrackingRequester{inner: inner, modelName: "model"}
	requester.maxOutputTokens = 50
	requester.reserve = func(ctx context.Context, in, out int64) (storage.TokenReservation, bool, error) {
		return store.ReserveExecutionTokens(ctx, "execution", in, out)
	}
	ctx := t.Context()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := requester.CreateResponse(ctx, request)
			results <- err
		}()
	}
	select {
	case <-inner.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first branch did not enter the provider")
	}
	var secondErr error
	select {
	case secondErr = <-results:
	case <-time.After(5 * time.Second):
		t.Fatal("second branch did not reach the shared reservation")
	}
	if !errors.Is(secondErr, modelruntime.ErrTokenBudgetExceeded) {
		t.Fatalf("second branch error = %v, want shared token budget exhaustion", secondErr)
	}
	close(inner.release)
	if err := <-results; err != nil {
		t.Fatalf("reserved branch error = %v", err)
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want one shared-budget reservation", got)
	}
}

func TestOlderCheckpointKeepsItsVersionAndUnlimitedTokenBudget(t *testing.T) {
	var state agentloop.State
	if err := json.Unmarshal([]byte(`{"task_settings_version":9,"execution":{"max_steps":3}}`), &state); err != nil {
		t.Fatal(err)
	}
	if state.TaskSettingsVersion != 9 || state.Execution.MaxSteps != 3 || state.Execution.TokenBudget != 0 {
		t.Fatalf("legacy task settings decoded as %#v", state)
	}
}

func TestTaskBudgetReasonPersistsAndRecoveryCanRaiseLimit(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("select", "select_tool_category", `{"category":"files"}`),
		hostTextResponse("completed after recovery"),
	}}
	config := runtimeTestConfig(t.TempDir(), t.TempDir(), provider)
	config.Execution.MaxSteps = 1
	client, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		if err := client.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("continue with enough budget")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: input, Execution: ExecutionOptions{MaxSteps: 2}}); !errors.Is(err, ErrTaskPaused) {
		t.Fatalf("RunTask error = %v, want a budget pause", err)
	}
	checkpoint, err := client.checkpoints.Load(context.Background(), client.checkpoints.CheckpointID(saved.ID))
	if err != nil || checkpoint.Steps != 2 {
		t.Fatalf("checkpoint steps = %d, error=%v; want task override to replace host default", checkpoint.Steps, err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := runtime.State(t.Context())
	state := view.Task
	if err != nil || state.Status != TaskPaused || state.ExecutionID == "" || client.IsSessionRunning(saved.ID) {
		t.Fatalf("paused state = %#v, err=%v", state, err)
	}
	paused, err := runtime.WaitTurn(context.Background(), state.ExecutionID)
	if err != nil || paused.Status != TaskPaused || paused.BudgetReason != BudgetMaxSteps {
		t.Fatalf("paused result = %#v, error=%v", paused, err)
	}
	if _, err := runtime.Recover(context.Background(), ExecutionOptions{MaxSteps: 10}); err != nil {
		t.Fatalf("Recover with raised budget: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	completed, err := runtime.WaitTurn(ctx, state.ExecutionID)
	if err != nil || completed.Status != TaskCompleted || completed.BudgetReason != "" {
		t.Fatalf("completed result = %#v, error=%v", completed, err)
	}
}

func TestRecoveryExecutionSettings(t *testing.T) {
	original := ExecutionOptions{MaxSteps: 1, MaxConcurrency: 2, ModelMaxAttempts: 2, ModelTimeout: 10 * time.Second, ToolTimeout: 20 * time.Second, TokenBudget: 400000}
	defaults := ExecutionOptions{MaxSteps: 1, MaxConcurrency: 3, ModelMaxAttempts: 4, ModelTimeout: 15 * time.Second, ToolTimeout: 25 * time.Second, TokenBudget: 500000}
	partial := defaults
	partial.MaxConcurrency = 5
	for _, tc := range []struct {
		name    string
		options []ExecutionOptions
		want    ExecutionOptions
	}{
		{"omitted", nil, original},
		{"empty", []ExecutionOptions{{}}, defaults},
		{"partial", []ExecutionOptions{{MaxConcurrency: 5}}, partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			config := runtimeTestConfig(t.TempDir(), t.TempDir(), &executionBudgetProvider{})
			config.Execution = defaults
			client, err := newTestCore(config)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close(context.Background())
			saved, err := client.CreateSession(ctx, json.RawMessage("null"))
			if err != nil {
				t.Fatal(err)
			}
			input := mustSettingsTaskInput(t, "check recovery")
			if _, err = client.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: input, Execution: original}); !errors.Is(err, ErrTaskPaused) {
				t.Fatal(err)
			}
			if _, err = client.ResumeTask(ctx, saved.ID, tc.options...); !errors.Is(err, ErrTaskPaused) {
				t.Fatalf("resume: %v", err)
			}
			if err := client.queue.wait(ctx); err != nil {
				t.Fatal(err)
			}
			fork, err := client.ForkPausedTask(ctx, saved.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{saved.ID, fork.ID} {
				cp, err := client.checkpoints.Load(ctx, client.checkpoints.CheckpointID(id))
				if err != nil {
					t.Fatal(err)
				}
				if got := ExecutionOptions(cp.State.Execution); got != tc.want {
					t.Fatalf("%s settings=%+v want %+v", id, got, tc.want)
				}
			}
			if err := client.Close(ctx); err != nil {
				t.Fatal(err)
			}
			config.Execution = ExecutionOptions{TokenBudget: 1}
			reopened, err := newTestCore(config)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close(context.Background())
			if _, err = reopened.ResumeTask(ctx, saved.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAdmittedResumeSurvivesStaleCheckpoint(t *testing.T) {
	saved := agentloop.ExecutionOptions{MaxSteps: 2, TokenBudget: 100}
	request := storedTurnRequest{Input: json.RawMessage("null")}
	request.prepareResume(saved)
	if request.Execution != ExecutionOptions(saved) {
		t.Fatal("first recovery did not inherit checkpoint limits")
	}
	// An explicit reset is durable even if the process exits before the next step.
	request.Execution = ExecutionOptions{}
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := decodeStoredTurnRequest(raw)
	if err != nil {
		t.Fatal(err)
	}
	recovered.prepareResume(saved)
	if !recovered.Resume || recovered.Execution != (ExecutionOptions{}) {
		t.Fatal("stale checkpoint overrode admitted limits")
	}
}
