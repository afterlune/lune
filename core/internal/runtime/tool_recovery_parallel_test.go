package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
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
}

func (t *parallelInterruptOnceTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        t.name,
		Description: "Host tool retried after interrupted execution.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *parallelInterruptOnceTool) Run(context.Context, json.RawMessage) publictool.Result {
	t.calls.Add(1)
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

	client, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close(context.Background()) }()

	// Simulate an unexpected process interruption during slow_read's first execution
	// after fast_read has finished cleanly in the same parallel batch.
	client.registry.SetToolCallController(func(ctx context.Context, call model.OutputFunctionCall, execute tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		return client.executeToolCall(ctx, call, func() (model.InputFunctionCallOutput, error) {
			if call.Name == "slow_read" && intAttempts.Add(1) == 1 {
				select {
				case <-fastDone:
				case <-ctx.Done():
					return model.InputFunctionCallOutput{}, ctx.Err()
				}
				intOnce.Do(func() { close(intStarted) })
				<-ctx.Done()
				return model.InputFunctionCallOutput{}, ctx.Err()
			}
			return execute()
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

	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })

	// Only slow_read should require recovery; fast_read already saved its completed result.
	recoveries, err := reopened.pendingToolRecoveries(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("pendingToolRecoveries: %v", err)
	}
	if len(recoveries) != 1 || recoveries[0].CallID != "call_slow" {
		t.Fatalf("pendingToolRecoveries = %#v, want only call_slow", recoveries)
	}

	reopenedRT, err := reopened.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer reopenedRT.Close(context.Background())

	events := subscribeTestEvents(t, reopened, saved.ID)
	if err := reopenedRT.ResolveToolRecovery(context.Background(), recoveries[0].InvocationID, ToolRecoveryRetry); err != nil {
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

	var sawRecoveredFast bool
	for {
		select {
		case ev := <-events:
			if ev.Kind == EventToolFinished && ev.Tool.ID == "call_fast" && ev.Tool.Recovered {
				sawRecoveredFast = true
			}
		default:
			goto checkedEvents
		}
	}
checkedEvents:
	if !sawRecoveredFast {
		t.Fatal("expected EventToolFinished with Recovered=true for completed sibling call_fast")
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
