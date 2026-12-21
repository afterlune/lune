package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
)

func TestActiveTurnWithoutCheckpointIsNotReplayedAfterUpgrade(t *testing.T) {
	provider := &scriptedHostProvider{}
	client := newProgrammaticCore(t, provider)
	ctx := context.Background()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	queueID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	executionID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(storedTurnRequest{Input: json.RawMessage(`"perform a side effect"`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.sessions.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: saved.ID, QueueID: queueID, ExecutionID: executionID, Request: request,
	}, mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: saved.ID, QueueID: queueID, ExecutionID: executionID, Status: TaskQueued})); err != nil {
		t.Fatal(err)
	}
	if _, err := client.sessions.SetQueuedTurnStatusWithEvent(ctx, saved.ID, queueID, storage.QueuedTurnActive,
		mustMarshalEvent(Event{Kind: EventTaskStarted, SessionID: saved.ID, QueueID: queueID, ExecutionID: executionID, Status: TaskRunning})); err != nil {
		t.Fatal(err)
	}
	runtime, err := client.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.WaitTurn(ctx, executionID)
	if err != nil || result.Status != TaskFailed {
		t.Fatalf("reconciled result = %#v, error=%v; want missing-checkpoint failure", result, err)
	}
	provider.mu.Lock()
	requests := provider.requests
	provider.mu.Unlock()
	if requests != 0 {
		t.Fatalf("provider saw %d calls while reconciling an old active turn", requests)
	}
}

func TestUnknownToolOutcomeCanBeSkippedAndReplayedWithoutExecution(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostTextResponse("unused")}}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runID := client.runtime.CheckpointID(saved.ID)
	executionID := "execution-test"
	invocationID := "tool-unknown-outcome"
	call := model.OutputFunctionCall{CallID: "call-unknown", Name: "read_file", Arguments: `{}`}
	if _, _, err := client.sessions.StartToolInvocation(context.Background(), storage.ToolInvocation{
		RunID: runID, InvocationID: invocationID, SessionID: saved.ID, ExecutionID: executionID, AgentID: "lead",
		CallID: call.CallID, Name: call.Name, Arguments: json.RawMessage(call.Arguments),
	}); err != nil {
		t.Fatalf("StartToolInvocation: %v", err)
	}
	childInvocationID := "tool-child-unknown-outcome"
	childRunID := runID + ":team-run:worker"
	if _, _, err := client.sessions.StartToolInvocation(context.Background(), storage.ToolInvocation{
		RunID: childRunID, InvocationID: childInvocationID, SessionID: saved.ID, ExecutionID: executionID, AgentID: "worker",
		CallID: "child-call", Name: "mcp__server__write", Arguments: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("StartToolInvocation for child: %v", err)
	}
	if err := client.checkpoints.Create(context.Background(), graph.Checkpoint[agentgraph.State]{
		FormatVersion: graph.CheckpointFormatVersion, RunID: runID, DefinitionID: "lune-v2", Revision: 1, NextID: 2,
		Invocations: []graph.Invocation[agentgraph.State]{{
			ID: "active-tool", Node: "execute_tool", Status: graph.InvocationReady,
			State: agentgraph.State{RunID: runID, ExecutionID: executionID, PendingIndex: 0,
				PendingCalls: []model.OutputFunctionCall{call}},
		}},
	}); err != nil {
		t.Fatalf("create pending checkpoint: %v", err)
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	pendingRequests, err := runtime.PendingRequests(context.Background())
	var requests []ToolRecoveryRequest
	for _, request := range pendingRequests {
		if request.ToolRecovery != nil {
			requests = append(requests, *request.ToolRecovery)
		}
	}
	if err != nil || len(requests) != 2 {
		t.Fatalf("PendingToolRecoveries = %#v, err=%v", requests, err)
	}
	seen := map[string]bool{}
	for _, request := range requests {
		seen[request.InvocationID] = true
	}
	if !seen[invocationID] || !seen[childInvocationID] {
		t.Fatalf("pending recovery requests = %#v", requests)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	recoveryErr := client.checkToolRecovery(context.Background(), saved.ID, TaskState{TaskID: "resume-task", ExecutionID: executionID})
	var required *ToolRecoveryRequiredError
	if !errors.As(recoveryErr, &required) || required.InvocationID != invocationID {
		t.Fatalf("checkToolRecovery error = %v", recoveryErr)
	}
	for i := 0; i < 2; i++ {
		event := <-events
		if event.Kind != EventToolRecoveryRequired || event.ToolRecovery == nil || !seen[event.ToolRecovery.InvocationID] {
			t.Fatalf("recovery event = %#v", event)
		}
	}
	if err := runtime.ResolveToolRecovery(context.Background(), invocationID, ToolRecoverySkip); err != nil {
		t.Fatalf("ResolveToolRecovery: %v", err)
	}
	if err := runtime.ResolveToolRecovery(context.Background(), childInvocationID, ToolRecoverySkip); err != nil {
		t.Fatalf("ResolveToolRecovery child: %v", err)
	}
	identity := publictool.CallIdentity{SessionID: saved.ID, TaskID: "resume-task", RunID: runID, ExecutionID: executionID, AgentID: "lead", InvocationID: invocationID}
	executed := false
	output, err := client.executeToolCall(publictool.WithCallIdentity(context.Background(), identity), call, func(context.Context) (model.InputFunctionCallOutput, error) {
		executed = true
		return model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText("unexpected execution")}, nil
	})
	if err != nil || executed || output.CallID != call.CallID {
		t.Fatalf("replayed skipped tool = %#v, executed=%v, err=%v", output, executed, err)
	}
	if output.Output.Text == nil || !strings.Contains(*output.Output.Text, "chose to skip") {
		t.Fatalf("skipped tool output = %#v", output.Output)
	}

	completedID := "tool-completed-result"
	completedCall := model.OutputFunctionCall{CallID: "call-completed", Name: "read_file", Arguments: `{}`}
	completedContext := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID: saved.ID, TaskID: "resume-task", RunID: runID, ExecutionID: executionID,
		AgentID: "lead", InvocationID: completedID,
	})
	executions := 0
	execute := func(context.Context) (model.InputFunctionCallOutput, error) {
		executions++
		return model.InputFunctionCallOutput{
			CallID: completedCall.CallID, Output: model.NewToolOutputText("saved result"),
			TranscriptOnly: []model.ContentPart{model.InputText{Text: "host-only transcript"}},
		}, nil
	}
	firstOutput, err := client.executeToolCall(completedContext, completedCall, execute)
	if err != nil {
		t.Fatalf("first tool execution: %v", err)
	}
	replayedOutput, err := client.executeToolCall(completedContext, completedCall, execute)
	if err != nil || executions != 1 || replayedOutput.CallID != firstOutput.CallID || len(replayedOutput.TranscriptOnly) != 1 {
		t.Fatalf("completed tool replay = %#v, calls=%d, err=%v", replayedOutput, executions, err)
	}
}

func TestLegacyRetryForNonIdempotentToolReturnsToRecoveryWithoutExecuting(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	ctx := context.Background()
	saved, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runID := client.runtime.CheckpointID(saved.ID)
	invocationID := "legacy-unsafe-retry"
	call := model.OutputFunctionCall{CallID: "call-write", Name: "mcp__server__write", Arguments: `{}`}
	if _, _, err := client.sessions.StartToolInvocation(ctx, storage.ToolInvocation{
		RunID: runID, InvocationID: invocationID, SessionID: saved.ID, ExecutionID: "execution-test", AgentID: "lead",
		CallID: call.CallID, Name: call.Name, Arguments: json.RawMessage(call.Arguments),
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.sessions.MarkToolInvocationUnknown(ctx, runID, invocationID); err != nil {
		t.Fatal(err)
	}
	if err := client.sessions.ResolveToolInvocation(ctx, saved.ID, runID, invocationID, storage.ToolInvocationRetry, nil); err != nil {
		t.Fatal(err)
	}

	identity := publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: saved.ID, RunID: runID, ExecutionID: "execution-test", AgentID: "lead", InvocationID: invocationID,
	})
	executed := false
	_, err = client.executeToolCall(identity, call, func(context.Context) (model.InputFunctionCallOutput, error) {
		executed = true
		return model.InputFunctionCallOutput{}, nil
	})
	if !errors.Is(err, ErrToolRecoveryRetryNotAllowed) {
		t.Fatalf("execute legacy retry error = %v, want retry policy rejection", err)
	}
	if executed {
		t.Fatal("non-idempotent tool executed from a legacy retry record")
	}
	record, err := client.sessions.GetToolInvocation(ctx, runID, invocationID)
	if err != nil || record.Status != storage.ToolInvocationUnknown {
		t.Fatalf("legacy retry record = %#v, err=%v; want unknown for host recovery", record, err)
	}
	if err := client.resolveToolRecovery(ctx, saved.ID, invocationID, ToolRecoverySkip); err != nil {
		t.Fatalf("skip reopened legacy retry: %v", err)
	}
}
