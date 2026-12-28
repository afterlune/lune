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

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type parallelFastTool struct {
	name     string
	calls    atomic.Int32
	finished chan struct{}
	once     sync.Once
}

func (t *parallelFastTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        t.name,
		Description: "Fast read-only host tool.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *parallelFastTool) Run(context.Context, json.RawMessage) publictool.Result {
	t.calls.Add(1)
	t.once.Do(func() { close(t.finished) })
	return publictool.Result{Output: "fast:ok"}
}

type parallelInterruptOnceTool struct {
	name  string
	calls atomic.Int32
	mu    sync.Mutex
	ids   []publictool.CallIdentity
}

func (t *parallelInterruptOnceTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        t.name,
		Description: "Host tool retried after interrupted execution.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *parallelInterruptOnceTool) Run(ctx context.Context, _ json.RawMessage) publictool.Result {
	t.calls.Add(1)
	t.mu.Lock()
	t.ids = append(t.ids, publictool.CallIdentityFromContext(ctx))
	t.mu.Unlock()
	return publictool.Result{Output: "interrupt:recovered"}
}

func TestParallelToolRecoveryReusesCompletedSiblingAndRetriesInterruptedCall(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	fastDone := make(chan struct{})
	intStarted := make(chan struct{})
	var intOnce sync.Once
	var intAttempts atomic.Int32
	fastTool := &parallelFastTool{name: "fast_read", finished: fastDone}
	intTool := &parallelInterruptOnceTool{name: "slow_read"}

	multiCallResp := &publicmodel.ModelResponse{
		ID:     "resp_parallel_calls",
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputFunctionCall{CallID: "call_fast", Name: "fast_read", Arguments: `{}`},
			publicmodel.OutputFunctionCall{CallID: "call_slow", Name: "slow_read", Arguments: `{}`},
		},
	}
	provider := &scriptedHostProvider{
		responses: []*publicmodel.ModelResponse{
			multiCallResp,
			hostTextResponse("recovered parallel batch"),
		},
	}
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.Tools = []publictool.Registration{
		{
			Tool: fastTool,
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "host", Description: "Host read tools"},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		},
		{
			Tool: intTool,
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "host", Description: "Host read tools"},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		},
	}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(context.Background()) }()

	var slowIdentitiesMu sync.Mutex
	var slowIdentities []publictool.CallIdentity
	// Simulate an unexpected process interruption during slow_read's first execution
	// after fast_read has finished cleanly in the same parallel batch.
	client.registry.SetToolCallController(func(ctx context.Context, call publicmodel.OutputFunctionCall, binding tool.ExecutionBinding, execute tool.ToolCallExecution) (publicmodel.InputFunctionCallOutput, error) {
		return client.executeToolCall(ctx, call, binding, func(execCtx context.Context) (publicmodel.InputFunctionCallOutput, error) {
			if call.Name == "slow_read" {
				slowIdentitiesMu.Lock()
				slowIdentities = append(slowIdentities, publictool.CallIdentityFromContext(execCtx))
				slowIdentitiesMu.Unlock()
			}
			if call.Name == "slow_read" && intAttempts.Add(1) == 1 {
				select {
				case <-fastDone:
				case <-execCtx.Done():
					return publicmodel.InputFunctionCallOutput{}, execCtx.Err()
				}
				intOnce.Do(func() { close(intStarted) })
				<-execCtx.Done()
				return publicmodel.InputFunctionCallOutput{}, execCtx.Err()
			}
			return execute(execCtx)
		})
	})

	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input: mustSettingsTaskInput(t, "run two parallel reads"),
	}, StartIfIdle); err != nil {
		t.Fatal(err)
	}

	select {
	case <-intStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for parallel tool batch")
	}

	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := client.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The receipt was committed before the interrupted batch checkpoint.
	// The new process no longer registers this tool.
	cfg.Tools = cfg.Tools[1:]
	reopened, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })

	// Only slow_read should require recovery; fast_read already saved its completed result.
	recoveries, err := reopened.pendingToolRecoveries(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("pendingToolRecoveries: %v", err)
	}
	if len(recoveries) != 1 || recoveries[0].CallID != "call_slow" || !recoveries[0].RetryAllowed {
		t.Fatalf("pendingToolRecoveries = %#v, want only call_slow with RetryAllowed=true", recoveries)
	}

	reopenedRT, err := reopened.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedRT.Close(context.Background())

	reopened.registry.SetToolCallController(func(ctx context.Context, call publicmodel.OutputFunctionCall, binding tool.ExecutionBinding, execute tool.ToolCallExecution) (publicmodel.InputFunctionCallOutput, error) {
		return reopened.executeToolCall(ctx, call, binding, func(execCtx context.Context) (publicmodel.InputFunctionCallOutput, error) {
			if call.Name == "slow_read" {
				slowIdentitiesMu.Lock()
				slowIdentities = append(slowIdentities, publictool.CallIdentityFromContext(execCtx))
				slowIdentitiesMu.Unlock()
			}
			return execute(execCtx)
		})
	})

	if err := reopenedRT.ResolveToolRecovery(context.Background(), recoveries[0].InvocationID, ToolRecoveryResolution{Decision: ToolRecoveryRetry}); err != nil {
		t.Fatalf("ResolveToolRecovery: %v", err)
	}

	resumed, err := reopened.ResumeTask(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("ResumeTask: %v", err)
	}
	if resumed.Status != TaskCompleted {
		t.Fatalf("resumed status = %v, want TaskCompleted", resumed.Status)
	}

	if fastTool.calls.Load() != 1 {
		t.Fatalf("fast_read calls = %d, want 1 (completed sibling must replay from store)", fastTool.calls.Load())
	}
	if intTool.calls.Load() != 1 {
		t.Fatalf("slow_read calls = %d, want 1 (only executed on retry after interrupted first attempt)", intTool.calls.Load())
	}
	slowIdentitiesMu.Lock()
	if len(slowIdentities) != 2 {
		slowIdentitiesMu.Unlock()
		t.Fatalf("slow_read attempt count = %d, want 2", len(slowIdentities))
	}
	firstID, secondID := slowIdentities[0], slowIdentities[1]
	slowIdentitiesMu.Unlock()
	if firstID.AttemptID == "" || secondID.AttemptID == "" || firstID.AttemptID == secondID.AttemptID {
		t.Fatalf("expected distinct attempt IDs across retry, got %q and %q", firstID.AttemptID, secondID.AttemptID)
	}
	if firstID.IdempotencyKey == "" || firstID.IdempotencyKey != recoveries[0].InvocationID || secondID.IdempotencyKey != firstID.IdempotencyKey {
		t.Fatalf("expected stable idempotency key %q, got %q and %q", recoveries[0].InvocationID, firstID.IdempotencyKey, secondID.IdempotencyKey)
	}

	events, err := reopenedRT.RecentRuntimeEvents(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var fastFinished int
	for _, ev := range events {
		if ev.Kind == EventToolFinished && ev.Tool.ID == "call_fast" {
			fastFinished++
		}
	}
	if fastFinished != 1 {
		t.Fatalf("expected a single durable completion for fast sibling, got %d", fastFinished)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.seenRequests) < 2 {
		t.Fatalf("provider seenRequests = %d, want >= 2", len(provider.seenRequests))
	}
	encoded, _ := json.Marshal(provider.seenRequests[1].Input)
	if !strings.Contains(string(encoded), "fast:ok") || !strings.Contains(string(encoded), "interrupt:recovered") {
		t.Fatalf("second model request missing expected outputs: %s", encoded)
	}
}

type idempotentWriteTool struct {
	name  string
	calls atomic.Int32
	mu    sync.Mutex
	ids   []publictool.CallIdentity
}

func (t *idempotentWriteTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        t.name,
		Description: "Write tool supporting idempotent retry when idempotent=true.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"idempotent":{"type":"boolean"}},"additionalProperties":false}`),
	}
}

func (t *idempotentWriteTool) SupportsIdempotentRetry(_ context.Context, raw json.RawMessage) bool {
	var args struct {
		Idempotent bool `json:"idempotent"`
	}
	return json.Unmarshal(raw, &args) == nil && args.Idempotent
}

func (t *idempotentWriteTool) Run(ctx context.Context, _ json.RawMessage) publictool.Result {
	t.calls.Add(1)
	t.mu.Lock()
	t.ids = append(t.ids, publictool.CallIdentityFromContext(ctx))
	t.mu.Unlock()
	return publictool.Result{Output: "idempotent:ok"}
}

func TestToolRecoveryRetryPolicyEnforcesReadOnlyOrIdempotentTool(t *testing.T) {
	ctx := context.Background()
	nonIdemp := &countedHostTool{name: "side_effect", permissionClass: publictool.PermissionWorkspaceWrite}
	idemp := &idempotentWriteTool{name: "idemp_write"}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("ok")}}
	cfg := testProtocolConfig(runtimeTestConfig(t.TempDir(), t.TempDir(), provider))
	cfg.Tools = []publictool.Registration{
		nonIdemp.registration(),
		{
			Tool: idemp,
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "host", Description: "Host test tools"},
				PermissionClass: publictool.PermissionWorkspaceWrite,
				ReadOnly:        false,
				AlwaysVisible:   true,
			},
		},
	}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(ctx) }()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runID := client.checkpoints.CheckpointID(saved.ID)
	executionID := "exec-retry-policy"

	// 1. Non-read-only tool without IdempotentTool: retry is rejected both in
	// resolveToolRecovery and if forced into ToolInvocationRetry in the store.
	invNonIdemp := "inv-non-idemp"
	callNonIdemp := publicmodel.OutputFunctionCall{CallID: "call-non-idemp", Name: "side_effect", Arguments: `{}`}
	if _, _, err := client.invocations.StartToolInvocation(ctx, storage.ToolInvocation{
		RunID: runID, InvocationID: invNonIdemp, SessionID: saved.ID, ExecutionID: executionID, AgentID: "lead",
		CallID: callNonIdemp.CallID, Name: callNonIdemp.Name, Arguments: json.RawMessage(callNonIdemp.Arguments),
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.invocations.MarkToolInvocationUnknown(ctx, runID, invNonIdemp); err != nil {
		t.Fatal(err)
	}
	if client.registry.RecoveryBinding(ctx, callNonIdemp.Name, json.RawMessage(callNonIdemp.Arguments)).RetryAllowed {
		t.Fatal("non-idempotent write tool must not allow recovery retry")
	}
	if err := client.resolveToolRecovery(ctx, saved.ID, invNonIdemp, ToolRecoveryResolution{Decision: ToolRecoveryRetry}); !errors.Is(err, ErrToolRecoveryRetryNotAllowed) {
		t.Fatalf("resolveToolRecovery(non-idemp, retry) err = %v, want ErrToolRecoveryRetryNotAllowed", err)
	}
	// Force retry status in store to verify executeToolCall re-checks the policy.
	if err := client.invocations.ResolveToolInvocation(ctx, saved.ID, runID, invNonIdemp, storage.ToolInvocationRetry, nil, nil); err != nil {
		t.Fatal(err)
	}
	idNonIdemp := publictool.CallIdentity{SessionID: saved.ID, RunID: runID, ExecutionID: executionID, AgentID: "lead", InvocationID: invNonIdemp}
	executed := false
	if _, err := client.executeToolCall(publictool.WithCallIdentity(ctx, idNonIdemp), callNonIdemp, client.registry.RecoveryBinding(ctx, callNonIdemp.Name, json.RawMessage(callNonIdemp.Arguments)), func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		executed = true
		return publicmodel.InputFunctionCallOutput{}, nil
	}); !errors.Is(err, ErrToolRecoveryRetryNotAllowed) || executed {
		t.Fatalf("executeToolCall forced retry err=%v executed=%v, want ErrToolRecoveryRetryNotAllowed without execution", err, executed)
	}

	// A rejected legacy retry returns to recovery so the host can supply a result.
	if record, err := client.invocations.GetToolInvocationForSession(ctx, saved.ID, invNonIdemp); err != nil || record.Status != storage.ToolInvocationUnknown {
		t.Fatalf("rejected retry record = %#v, err=%v; want unknown", record, err)
	}
	for _, bad := range []ToolRecoveryResolution{
		{Decision: ToolRecoveryResolve, Output: " "}, {Decision: ToolRecoveryResolve, Output: "\xff"}, {Decision: ToolRecoverySkip, Output: "unexpected"},
	} {
		if err := client.resolveToolRecovery(ctx, saved.ID, invNonIdemp, bad); err == nil {
			t.Fatal("invalid recovery accepted")
		}
	}
	choice := ToolRecoveryResolution{Decision: ToolRecoveryResolve, Output: strings.Repeat("验证", publictool.OutputMaxBytes)}
	if err := client.resolveToolRecovery(ctx, saved.ID, invNonIdemp, choice); err != nil {
		t.Fatal(err)
	}
	if err := client.resolveToolRecovery(ctx, saved.ID, invNonIdemp, choice); err == nil {
		t.Fatal("second resolution accepted")
	}
	got, err := client.executeToolCall(publictool.WithCallIdentity(ctx, idNonIdemp), callNonIdemp, client.registry.RecoveryBinding(ctx, callNonIdemp.Name, json.RawMessage(callNonIdemp.Arguments)), func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		t.Fatal("resolved call executed again")
		return publicmodel.InputFunctionCallOutput{}, nil
	})
	if err != nil || got.Output.Text == nil || !strings.HasPrefix(*got.Output.Text, "Host-supplied") || !strings.Contains(*got.Output.Text, "验证") || len(*got.Output.Text) > publictool.OutputMaxBytes {
		t.Fatalf("missing or unbounded manual output: %v", err)
	}

	// 2. IdempotentTool: rejected when args declare idempotent=false.
	if client.registry.RecoveryBinding(ctx, "idemp_write", json.RawMessage(`{"idempotent":false}`)).RetryAllowed {
		t.Fatal("idemp_write with idempotent=false must not allow recovery retry")
	}

	// 3. IdempotentTool: allowed when args declare idempotent=true, with fresh AttemptID and stable IdempotencyKey.
	invIdemp := "inv-idemp-ok"
	callIdemp := publicmodel.OutputFunctionCall{CallID: "call-idemp-ok", Name: "idemp_write", Arguments: `{"idempotent":true}`}
	idIdemp := publictool.CallIdentity{SessionID: saved.ID, RunID: runID, ExecutionID: executionID, AgentID: "lead", InvocationID: invIdemp}
	var seen []publictool.CallIdentity
	execCtx := publictool.WithCallIdentity(ctx, idIdemp)
	if _, err := client.executeToolCall(execCtx, callIdemp, client.registry.RecoveryBinding(execCtx, callIdemp.Name, json.RawMessage(callIdemp.Arguments)), func(c context.Context) (publicmodel.InputFunctionCallOutput, error) {
		seen = append(seen, publictool.CallIdentityFromContext(c))
		return publicmodel.InputFunctionCallOutput{}, errors.New("simulated crash")
	}); err == nil {
		t.Fatal("expected simulated crash error")
	}
	if err := client.invocations.MarkToolInvocationUnknown(ctx, runID, invIdemp); err != nil {
		t.Fatal(err)
	}
	if err := client.resolveToolRecovery(ctx, saved.ID, invIdemp, ToolRecoveryResolution{Decision: ToolRecoveryRetry}); err != nil {
		t.Fatalf("resolveToolRecovery(idemp, retry) err = %v", err)
	}
	if _, err := client.executeToolCall(execCtx, callIdemp, client.registry.RecoveryBinding(execCtx, callIdemp.Name, json.RawMessage(callIdemp.Arguments)), func(c context.Context) (publicmodel.InputFunctionCallOutput, error) {
		seen = append(seen, publictool.CallIdentityFromContext(c))
		return publicmodel.InputFunctionCallOutput{CallID: callIdemp.CallID, Output: publicmodel.NewToolOutputText("ok")}, nil
	}); err != nil {
		t.Fatalf("executeToolCall(idemp retry) err = %v", err)
	}
	if len(seen) != 2 || seen[0].AttemptID == "" || seen[1].AttemptID == "" || seen[0].AttemptID == seen[1].AttemptID {
		t.Fatalf("expected two distinct AttemptIDs for idempotent retry, got %#v", seen)
	}
	if seen[0].IdempotencyKey != invIdemp || seen[1].IdempotencyKey != invIdemp {
		t.Fatalf("expected stable IdempotencyKey=%q, got %#v", invIdemp, seen)
	}
}
