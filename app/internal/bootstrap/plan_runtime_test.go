package bootstrap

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
	"github.com/afterlune/lune/app/extensions/mcp"
	workflowplan "github.com/afterlune/lune/app/extensions/workflow/plan"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type planRuntimeProvider struct {
	mu        sync.Mutex
	requests  []model.ModelRequest
	responses []*model.ModelResponse
}

func (p *planRuntimeProvider) Name() string { return "stub" }

func (p *planRuntimeProvider) CreateResponse(_ context.Context, request model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, request)
	if len(p.responses) == 0 {
		return nil, errors.New("plan test provider ran out of responses")
	}
	response := p.responses[0]
	p.responses = p.responses[1:]
	return response, nil
}

func (p *planRuntimeProvider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, request, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response})
	}
	return response, err
}

func (p *planRuntimeProvider) snapshotRequests() []model.ModelRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.ModelRequest(nil), p.requests...)
}

func newPlanCodingRuntime(t *testing.T, workspace, stateDir string, provider model.Provider, sessions core.SessionStore, extraTools ...tool.Registration) *Runtime {
	t.Helper()
	project, _ := testProjectWithProvider()
	config := core.Config{
		Workspace: workspace, StateDir: stateDir, ProjectConfig: &project,
		ModelProviders: map[string]model.Provider{"stub": provider},
		SessionStore:   sessions, Tools: extraTools,
	}
	runtime, err := New(Config{Config: config, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func modelRequestText(request model.ModelRequest) string {
	if request.Input == nil {
		return ""
	}
	var parts []string
	for _, item := range request.Input.Items {
		if message, ok := item.(model.InputMessage); ok && message.Content.Text != nil {
			parts = append(parts, *message.Content.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func completedText(text string) *model.ModelResponse {
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: text}}},
	}}
}

func TestCodingPlanTurnInjectsInstructionsAndClearsAfterExit(t *testing.T) {
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{
		completedText("<proposed_plan>Inspect the repository.</proposed_plan>"),
		completedText("done"),
	}}
	workspace := t.TempDir()
	runtime := newPlanCodingRuntime(t, workspace, t.TempDir(), provider, nil)
	defer runtime.Close(context.Background())
	ctx := context.Background()
	session, err := runtime.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	planInput, err := core.NewTaskInput("plan this change")
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: planInput, Extensions: workflowplan.TurnExtensions(true)})
	if err != nil || result.Status != core.TaskCompleted || workflowplan.Extract(result.Response) == nil {
		t.Fatalf("Plan turn = %#v, error=%v", result, err)
	}
	executeInput, err := core.NewTaskInput("execute the plan")
	if err != nil {
		t.Fatal(err)
	}
	result, err = runtime.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: executeInput})
	if err != nil || result.Status != core.TaskCompleted {
		t.Fatalf("normal turn = %#v, error=%v", result, err)
	}
	requests := provider.snapshotRequests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2", len(requests))
	}
	if got := strings.Count(modelRequestText(requests[0]), workflowplan.ModeInstructions); got != 1 {
		t.Fatalf("active Plan instructions count = %d, want 1", got)
	}
	cleared := modelRequestText(requests[1])
	latest := strings.LastIndex(cleared, "[Runtime context]")
	const permissions = "Execution permissions: full-access"
	if !strings.Contains(modelRequestText(requests[0]), permissions) || latest < 0 || !strings.Contains(cleared[latest:], permissions) {
		t.Fatal("Plan must preserve the configured execution permissions on entry and exit")
	}
	if strings.Count(cleared, workflowplan.ModeInstructions) != 1 || strings.Contains(cleared[latest:], "Task mode: Plan") {
		t.Fatalf("Plan context was duplicated or not cleared: %q", cleared)
	}
}

func TestImplementPlanUserInput(t *testing.T) {
	for _, tc := range []struct {
		mode workflowplan.ImplementationMode
		want string
	}{
		{workflowplan.ImplementSameContext, "Implement the plan."},
		{workflowplan.ImplementNewContext, "Implement the following plan. This is a new session without the previous conversation.\n\nInspect the repository."},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			provider := &planRuntimeProvider{responses: []*model.ModelResponse{
				completedText("<proposed_plan>Inspect the repository.</proposed_plan>"), completedText("done"), completedText("again"),
			}}
			runtime := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), provider, nil)
			defer runtime.Close(context.Background())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			id := mustCreatePlanSession(t, runtime)
			input, err := core.NewTaskInput("original planning request")
			if err != nil {
				t.Fatal(err)
			}
			source, err := runtime.RunTask(ctx, core.TaskRequest{SessionID: id, Input: input, Extensions: workflowplan.TurnExtensions(true)})
			if err != nil {
				t.Fatal(err)
			}
			impl, err := runtime.ImplementPlan(ctx, id, source.ExecutionID, workflowplan.ImplementationOptions{SubmissionID: "implement", Mode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			session, err := runtime.OpenSessionRuntime(ctx, impl.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close(context.Background())
			result, err := session.WaitTurn(ctx, impl.Submission.ExecutionID)
			if err != nil || result.Status != core.TaskCompleted {
				t.Fatalf("implementation status=%s error=%v", result.Status, err)
			}
			replayed, err := runtime.ImplementPlan(ctx, id, source.ExecutionID, workflowplan.ImplementationOptions{SubmissionID: "implement", Mode: tc.mode})
			if err != nil || replayed.SessionID != impl.SessionID || replayed.Submission.ExecutionID != impl.Submission.ExecutionID {
				t.Fatalf("duplicate submission: %+v %v", replayed, err)
			}
			requests := provider.snapshotRequests()
			if len(requests) != 2 {
				t.Fatalf("got %d requests", len(requests))
			}
			got := modelRequestText(requests[1])
			if !strings.HasSuffix(got, "\n"+tc.want) || strings.Contains(got, "original planning request") != (tc.mode == workflowplan.ImplementSameContext) {
				t.Fatalf("unexpected implementation context: %q", got)
			}
			if tc.mode == workflowplan.ImplementNewContext {
				again, err := runtime.ImplementPlan(ctx, id, source.ExecutionID, workflowplan.ImplementationOptions{SubmissionID: "again", Mode: tc.mode})
				if err != nil || again.SessionID == impl.SessionID || again.Submission.ExecutionID == impl.Submission.ExecutionID {
					t.Fatalf("explicit rerun: %+v %v", again, err)
				}
				rt, err := runtime.OpenSessionRuntime(ctx, again.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				defer rt.Close(context.Background())
				if res, err := rt.WaitTurn(ctx, again.Submission.ExecutionID); err != nil || res.Status != core.TaskCompleted {
					t.Fatal(res.Status, err)
				}
				if err := session.Close(ctx); err != nil {
					t.Fatal(err)
				}
				if err := runtime.DeleteSession(ctx, impl.SessionID); err != nil {
					t.Fatal(err)
				}
				if _, err := runtime.ImplementPlan(ctx, id, source.ExecutionID, workflowplan.ImplementationOptions{SubmissionID: "implement", Mode: tc.mode}); err == nil {
					t.Fatal("deleted target silently recreated")
				}
			}
		})
	}
}

type queuedPlanProvider struct {
	mu       sync.Mutex
	requests []model.ModelRequest
	blocked  bool
	entered  chan struct{}
	release  chan struct{}
}

func (p *queuedPlanProvider) Name() string { return "stub" }
func (p *queuedPlanProvider) CreateResponse(ctx context.Context, request model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.mu.Lock()
	p.requests = append(p.requests, request)
	block := !p.blocked
	p.blocked = true
	p.mu.Unlock()
	if block {
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return completedText("done"), nil
}
func (p *queuedPlanProvider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, request, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response})
	}
	return response, err
}

func TestQueuedPlanTurnPreservesOpaqueExtensionState(t *testing.T) {
	provider := &queuedPlanProvider{entered: make(chan struct{}), release: make(chan struct{})}
	runtime := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), provider, nil)
	defer runtime.Close(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := runtime.OpenSessionRuntime(ctx, mustCreatePlanSession(t, runtime))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close(context.Background())
	ordinary, err := core.NewTaskInput("block ordinary")
	if err != nil {
		t.Fatal(err)
	}
	first, err := session.SubmitTurn(ctx, core.TurnRequest{Input: ordinary}, core.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	<-provider.entered
	planInput, err := core.NewTaskInput("queued plan")
	if err != nil {
		t.Fatal(err)
	}
	queued, err := session.SubmitTurn(ctx, core.TurnRequest{Input: planInput, Extensions: workflowplan.TurnExtensions(true)}, core.QueueInput)
	if err != nil {
		t.Fatal(err)
	}
	close(provider.release)
	for _, executionID := range []string{first.ExecutionID, queued.ExecutionID} {
		result, err := session.WaitTurn(ctx, executionID)
		if err != nil || result.Status != core.TaskCompleted {
			t.Fatalf("turn %s = %#v, error=%v", executionID, result, err)
		}
	}
	provider.mu.Lock()
	requests := append([]model.ModelRequest(nil), provider.requests...)
	provider.mu.Unlock()
	planRequests := 0
	for _, request := range requests {
		text := modelRequestText(request)
		if strings.Contains(text, "queued plan") {
			planRequests++
			if strings.Count(text, workflowplan.ModeInstructions) != 1 {
				t.Fatalf("queued Plan request lost its extension state: %q", text)
			}
		}
	}
	if planRequests == 0 {
		t.Fatal("queued Plan turn did not reach the provider")
	}
}

func mustCreatePlanSession(t *testing.T, runtime *Runtime) string {
	t.Helper()
	session, err := runtime.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	return session.ID
}

type planPauseTool struct{}

func (planPauseTool) Definition() model.FunctionTool {
	return model.FunctionTool{Name: "plan_pause", Description: "Pause a Plan turn for recovery testing.", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
}

func (planPauseTool) Run(context.Context, json.RawMessage) tool.Result {
	return tool.Result{Err: &tool.SuspendError{WaitID: "plan-pause", Kind: "test", PauseTurn: true}}
}

func planPauseRegistration() tool.Registration {
	return tool.Registration{
		Tool:     planPauseTool{},
		Metadata: tool.Metadata{Category: tool.Category{Name: "test", Description: "Plan recovery test tools"}, PermissionClass: tool.PermissionWorkspaceRead, AlwaysVisible: true},
	}
}

func TestPlanExtensionStateSurvivesPauseAndRestart(t *testing.T) {
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "pause-plan", Name: "plan_pause", Arguments: `{}`}}},
		completedText("<proposed_plan>Resume the paused task.</proposed_plan>"),
	}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	sessions := storageMemory.NewSessionStore()
	runtime := newPlanCodingRuntime(t, workspace, stateDir, provider, sessions, planPauseRegistration())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := runtime.CreateSessionWithSettings(ctx, json.RawMessage("null"), core.SessionSettings{MaxOutputTokens: new(int64(4321))})
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("pause while planning")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := runtime.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input, Extensions: workflowplan.TurnExtensions(true)})
	if !errors.Is(err, core.ErrTaskPaused) || paused.Status != core.TaskPaused {
		t.Fatalf("paused result = %#v, error=%v", paused, err)
	}
	sr, err := runtime.OpenSessionRuntimeReadOnly(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := sr.ControlView(ctx)
	if err != nil || view.State.Task.MaxOutputTokens != 4321 {
		t.Fatal("incorrect paused limits", err)
	}
	if err := sr.Close(ctx); err != nil {
		t.Fatal(err)
	}
	waits, err := runtime.PendingExternalWaits(ctx, session.ID)
	if err != nil || len(waits) != 1 {
		t.Fatalf("pending waits = %#v, error=%v", waits, err)
	}
	if err := runtime.CompleteExternalWait(ctx, session.ID, waits[0].ID, core.ExternalWaitResult{Output: "continue"}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(ctx); err != nil {
		t.Fatal(err)
	}

	reopened := newPlanCodingRuntime(t, workspace, stateDir, provider, sessions, planPauseRegistration())
	defer reopened.Close(context.Background())
	result, err := reopened.ResumeTask(ctx, session.ID)
	if err != nil || result.Status != core.TaskCompleted || workflowplan.Extract(result.Response) == nil {
		t.Fatalf("resumed Plan task = %#v, error=%v", result, err)
	}
	requests := provider.snapshotRequests()
	for _, req := range requests {
		if req.MaxOutputTokens == nil || *req.MaxOutputTokens != 4321 {
			t.Fatal("output limit lost across checkpoint")
		}
	}
	if len(requests) != 2 || strings.Count(modelRequestText(requests[1]), workflowplan.ModeInstructions) != 1 ||
		strings.Count(modelRequestText(requests[1]), "Execution permissions: workspace") != 1 ||
		strings.Count(modelRequestText(requests[1]), "Shell: ") != 1 {
		t.Fatalf("paused Plan extension state was not restored: requests=%d", len(requests))
	}
}

func TestWithdrawnPlanCannotBeImplemented(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			var store core.SessionStore = storageMemory.NewSessionStore()
			if backend == "sqlite" {
				db, err := session.Open(filepath.Join(t.TempDir(), "session.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				store = db
			}
			p := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("<proposed_plan>Inspect the repository.</proposed_plan>")}}
			rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, store)
			defer rt.Close(context.Background())
			sid := mustCreatePlanSession(t, rt)
			in, _ := core.NewTaskInput("prepare")
			turn, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sid, Input: in, Extensions: workflowplan.TurnExtensions(true)})
			if err != nil {
				t.Fatal(err)
			}
			runtime, err := rt.OpenSessionRuntimeReadOnly(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			defer runtime.Close(ctx)
			check := func(want string) {
				t.Helper()
				_, id, err := rt.IdleTurnSource(ctx, sid)
				if err != nil || id != want {
					t.Fatal("admission source", id, err)
				}
				v, err := runtime.TimelineSince(ctx, "", 0)
				if err != nil || v.CompletedSourceID() != want {
					t.Fatal("initial timeline source", err)
				}
				delta, err := runtime.TimelineSince(ctx, v.Revision, 0)
				if err != nil || delta.CompletedSourceID() != want {
					t.Fatal("unchanged timeline source", err)
				}
			}
			check(turn.ExecutionID)
			if _, err = rt.RewindSession(ctx, sid, 1); err != nil {
				t.Fatal(err)
			}
			check("")
			_, err = rt.ImplementPlan(ctx, sid, turn.ExecutionID, workflowplan.ImplementationOptions{SubmissionID: "removed-plan", Mode: workflowplan.ImplementSameContext})
			if !errors.Is(err, workflowplan.ErrPlanOutdated) {
				t.Fatalf("expected stale plan after rewind, got %v", err)
			}
		})
	}
}
