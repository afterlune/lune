package runtime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const testPauseToolName = "test_pause"

type testPauseTool struct{}

func (testPauseTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        testPauseToolName,
		Description: "Test-only tool that durably pauses the turn via SuspendError(PauseTurn: true).",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"}},"additionalProperties":true}`),
	}
}

func (testPauseTool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	id := publictool.CallIdentityFromContext(ctx)
	waitID := id.InvocationID
	if waitID == "" {
		waitID = "test-pause-wait"
	}
	return publictool.Result{
		Err: &publictool.SuspendError{
			WaitID:    waitID,
			Kind:      testPauseToolName,
			Reason:    "waiting for test input",
			Metadata:  args,
			PauseTurn: true,
		},
	}
}

func pauseToolRegistration() publictool.Registration {
	return publictool.Registration{
		Tool: testPauseTool{},
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "test", Description: "Test tools."},
			PermissionClass: publictool.PermissionWorkspaceRead,
			ReadOnly:        false,
			AlwaysVisible:   true,
		},
	}
}

func askUserToolCallResponse(question string, options []string) *publicmodel.ModelResponse {
	items := make([]map[string]string, len(options))
	for i, opt := range options {
		items[i] = map[string]string{"label": opt, "description": opt}
	}
	args, _ := json.Marshal(map[string]any{"prompt": question, "options": items})
	return hostToolCallResponse("pause-call", testPauseToolName, string(args))
}

func waitPendingPause(t *testing.T, runtime *SessionRuntime, executionID string) ExternalWaitInfo {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		requests, err := runtime.PendingRequests(context.Background())
		if err != nil {
			t.Fatalf("PendingRequests: %v", err)
		}
		for _, req := range requests {
			if req.Kind == PendingExternalWaitRequest && req.ExternalWait != nil && req.ExternalWait.ExecutionID == executionID {
				return *req.ExternalWait
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending pause on execution %q", executionID)
	return ExternalWaitInfo{}
}

type asyncTurnOutcome struct {
	result TurnResult
	err    error
}

func waitTurnAsync(runtime *SessionRuntime, executionID string) <-chan asyncTurnOutcome {
	ch := make(chan asyncTurnOutcome, 1)
	go func() {
		res, err := runtime.WaitTurn(context.Background(), executionID)
		ch <- asyncTurnOutcome{result: res, err: err}
	}()
	return ch
}

func waitTurnResult(t *testing.T, ch <-chan asyncTurnOutcome) asyncTurnOutcome {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for turn result")
		return asyncTurnOutcome{}
	}
}
