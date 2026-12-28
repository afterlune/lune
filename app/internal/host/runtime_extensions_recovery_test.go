package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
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
	if _, _, err := client.queue.store.EnqueueTurn(ctx, storage.QueuedTurn{
		SessionID: saved.ID, QueueID: queueID, ExecutionID: executionID, Request: request,
	}, mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: saved.ID, QueueID: queueID, ExecutionID: executionID, Status: TaskQueued})); err != nil {
		t.Fatal(err)
	}
	if _, err := client.queue.store.SetQueuedTurnWithEvent(ctx, saved.ID, queueID, storage.QueuedTurnActive, request,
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
	runID := client.checkpoints.CheckpointID(saved.ID)
	executionID := "execution-test"
	invocationID := "tool-unknown-outcome"
	call := publicmodel.OutputFunctionCall{CallID: "call-unknown", Name: "read_file", Arguments: `{}`}
	if _, _, err := client.invocations.StartToolInvocation(context.Background(), storage.ToolInvocation{
		RunID: runID, InvocationID: invocationID, SessionID: saved.ID, ExecutionID: executionID, AgentID: "lead",
		CallID: call.CallID, Name: call.Name, Arguments: json.RawMessage(call.Arguments),
	}); err != nil {
		t.Fatalf("StartToolInvocation: %v", err)
	}
	childInvocationID := "tool-child-unknown-outcome"
	childRunID := runID + ":subagent-run:worker"
	if _, _, err := client.invocations.StartToolInvocation(context.Background(), storage.ToolInvocation{
		RunID: childRunID, InvocationID: childInvocationID, SessionID: saved.ID, ExecutionID: executionID, AgentID: "worker",
		CallID: "child-call", Name: "mcp__server__write", Arguments: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("StartToolInvocation for child: %v", err)
	}
	if err := client.checkpoints.Create(context.Background(), agentloop.Checkpoint{StepResult: agentloop.StepResult{State: agentloop.State{
		RunID:       runID,
		ExecutionID: executionID,
		Batch: lune.Batch[publicmodel.OutputFunctionCall]{PendingIndex: 0,
			PendingCalls: []publicmodel.OutputFunctionCall{call}},
	}}}); err != nil {
		t.Fatalf("create pending checkpoint: %v", err)
	}
	inspect, err := client.OpenSessionRuntimeReadOnly(t.Context(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		snapshot, err := inspect.View(t.Context())
		if err != nil || len(snapshot.Pending) != 2 {
			t.Fatalf("inspection %v, pending=%d", err, len(snapshot.Pending))
		}
		if _, err := inspect.PendingRequests(t.Context()); err != nil {
			t.Fatal(err)
		}
		record, err := client.invocations.GetToolInvocationForSession(t.Context(), saved.ID, invocationID)
		if err != nil || record.Status != storage.ToolInvocationRunning {
			t.Fatal("read changed receipt", err, record.Status)
		}
	}
	if err := inspect.Close(t.Context()); err != nil {
		t.Fatal(err)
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
	if err := runtime.ResolveToolRecovery(context.Background(), invocationID, ToolRecoveryResolution{Decision: ToolRecoverySkip}); err != nil {
		t.Fatalf("ResolveToolRecovery: %v", err)
	}
	if err := runtime.ResolveToolRecovery(context.Background(), childInvocationID, ToolRecoveryResolution{Decision: ToolRecoverySkip}); err != nil {
		t.Fatalf("ResolveToolRecovery child: %v", err)
	}
	identity := publictool.CallIdentity{SessionID: saved.ID, TaskID: "resume-task", RunID: runID, ExecutionID: executionID, AgentID: "lead", InvocationID: invocationID}
	executed := false
	output, err := client.executeToolCall(publictool.WithCallIdentity(context.Background(), identity), call, tool.ExecutionBinding{}, func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		executed = true
		return publicmodel.InputFunctionCallOutput{CallID: call.CallID, Output: publicmodel.NewToolOutputText("unexpected execution")}, nil
	})
	if err != nil || executed || output.CallID != call.CallID {
		t.Fatalf("replayed skipped tool = %#v, executed=%v, err=%v", output, executed, err)
	}
	if output.Output.Text == nil || !strings.Contains(*output.Output.Text, "chose to skip") {
		t.Fatalf("skipped tool output = %#v", output.Output)
	}

	completedID := "tool-completed-result"
	completedCall := publicmodel.OutputFunctionCall{CallID: "call-completed", Name: "read_file", Arguments: `{}`}
	completedContext := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID: saved.ID, TaskID: "resume-task", RunID: runID, ExecutionID: executionID,
		AgentID: "lead", InvocationID: completedID,
	})
	executions := 0
	execute := func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		executions++
		return publicmodel.InputFunctionCallOutput{
			CallID: completedCall.CallID, Output: publicmodel.NewToolOutputText("saved result"),
			TranscriptOnly: []publicmodel.ContentPart{publicmodel.InputText{Text: "host-only transcript"}},
		}, nil
	}
	firstOutput, err := client.executeToolCall(completedContext, completedCall, tool.ExecutionBinding{}, execute)
	if err != nil {
		t.Fatalf("first tool execution: %v", err)
	}
	replayedOutput, err := client.executeToolCall(completedContext, completedCall, tool.ExecutionBinding{}, execute)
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
	runID := client.checkpoints.CheckpointID(saved.ID)
	invocationID := "legacy-unsafe-retry"
	call := publicmodel.OutputFunctionCall{CallID: "call-write", Name: "mcp__server__write", Arguments: `{}`}
	if _, _, err := client.invocations.StartToolInvocation(ctx, storage.ToolInvocation{
		RunID: runID, InvocationID: invocationID, SessionID: saved.ID, ExecutionID: "execution-test", AgentID: "lead",
		CallID: call.CallID, Name: call.Name, Arguments: json.RawMessage(call.Arguments),
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.invocations.MarkToolInvocationUnknown(ctx, runID, invocationID); err != nil {
		t.Fatal(err)
	}
	if err := client.invocations.ResolveToolInvocation(ctx, saved.ID, runID, invocationID, storage.ToolInvocationRetry, nil, nil); err != nil {
		t.Fatal(err)
	}

	identity := publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		SessionID: saved.ID, RunID: runID, ExecutionID: "execution-test", AgentID: "lead", InvocationID: invocationID,
	})
	executed := false
	_, err = client.executeToolCall(identity, call, tool.ExecutionBinding{}, func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		executed = true
		return publicmodel.InputFunctionCallOutput{}, nil
	})
	if !errors.Is(err, ErrToolRecoveryRetryNotAllowed) {
		t.Fatalf("execute legacy retry error = %v, want retry policy rejection", err)
	}
	if executed {
		t.Fatal("non-idempotent tool executed from a legacy retry record")
	}
	record, err := client.invocations.GetToolInvocationForSession(ctx, saved.ID, invocationID)
	if err != nil || record.Status != storage.ToolInvocationUnknown {
		t.Fatalf("legacy retry record = %#v, err=%v; want unknown for host recovery", record, err)
	}
	if err := client.resolveToolRecovery(ctx, saved.ID, invocationID, ToolRecoveryResolution{Decision: ToolRecoverySkip}); err != nil {
		t.Fatalf("skip reopened legacy retry: %v", err)
	}
}

func TestSettledOutputRequiresExactOperation(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	who := publictool.CallIdentity{SessionID: saved.ID, RunID: c.checkpoints.CheckpointID(saved.ID), AgentID: "lead", ExecutionID: "exec", InvocationID: "inv"}
	ctx := publictool.WithCallIdentity(t.Context(), who)
	call := publicmodel.OutputFunctionCall{CallID: "c", Name: "inspect", Arguments: "{}"}
	if _, ok, err := c.settledOutput(ctx, call); ok || err != nil {
		t.Fatalf("unstarted: %v %v", ok, err)
	}
	intent := toolIntent(who, call)
	intent.TargetFingerprint = c.registry.RecoveryBinding(ctx, call.Name, intent.Arguments).Fingerprint
	if _, created, err := c.invocations.StartToolInvocation(ctx, intent); !created || err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.settledOutput(ctx, call); ok || err == nil {
		t.Fatal("unresolved receipt treated as unstarted")
	}
	output, err := encodeToolCallOutput(publicmodel.InputFunctionCallOutput{CallID: "c", Output: publicmodel.NewToolOutputText("previous")})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.invocations.SaveToolInvocationOutput(ctx, who.RunID, who.InvocationID, storage.ToolInvocationCompleted, output, nil, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	got, ok, err := c.settledOutput(ctx, call)
	if err != nil || !ok || got.Output.Text == nil || *got.Output.Text != "previous" {
		t.Fatal("lost result", err)
	}
	call.Arguments = `{"other":true}`
	if _, ok, err := c.settledOutput(ctx, call); ok || !errors.Is(err, storage.ErrCheckpointConflict) {
		t.Fatal("mismatched receipt accepted")
	}
	if _, _, err := c.invocations.StartToolInvocation(ctx, toolIntent(who, call)); err == nil {
		t.Fatal("conflicting arguments reused")
	}
}

type observedTool struct {
	*countedHostTool
	observed bool
	pending  bool
}

func (t *observedTool) LookupInvocation(ctx context.Context, _ json.RawMessage) (publictool.InvocationResult, bool, error) {
	if t.pending {
		return publictool.InvocationResult{}, false, publictool.ErrObservationPending
	}
	if publictool.InvocationID(ctx) != "inv" || !t.observed {
		return publictool.InvocationResult{}, false, nil
	}
	if t.name == "command" {
		exit := 17
		return publictool.InvocationResult{Output: "clipped", Command: &publictool.CommandInfo{Status: publictool.CommandFailed, ExitCode: &exit}}, true, nil
	}
	return publictool.InvocationResult{Output: "already completed"}, true, nil
}

func TestVerifiedInvocationLookupCommitsWithoutDispatch(t *testing.T) {
	op := &observedTool{countedHostTool: &countedHostTool{name: "process", permissionClass: publictool.PermissionCommand}, observed: true}
	reg := op.registration()
	reg.Tool = op
	c := newProgrammaticCore(t, &scriptedHostProvider{}, reg)
	saved, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	who := publictool.CallIdentity{SessionID: saved.ID, RunID: c.checkpoints.CheckpointID(saved.ID), AgentID: "lead", ExecutionID: "exec", InvocationID: "inv"}
	ctx := publictool.WithCallIdentity(t.Context(), who)
	call := publicmodel.OutputFunctionCall{CallID: "c", Name: op.name, Arguments: "{}"}
	intent := toolIntent(who, call)
	intent.TargetFingerprint = c.registry.RecoveryBinding(ctx, call.Name, intent.Arguments).Fingerprint
	if _, created, err := c.invocations.StartToolInvocation(ctx, intent); !created || err != nil {
		t.Fatal(err)
	}
	op.pending = true
	if items, err := c.executionRecoveries(ctx, saved.ID, "exec", "", false); err != nil || len(items) != 0 {
		t.Fatal("inspection unavailable", err)
	}
	if _, err := c.executionRecoveries(ctx, saved.ID, "exec", "", true); !errors.Is(err, publictool.ErrObservationPending) {
		t.Fatal("unguarded takeover", err)
	}
	if row, err := c.invocations.GetToolInvocationForSession(ctx, saved.ID, "inv"); err != nil || row.Status != storage.ToolInvocationRunning {
		t.Fatal("lost claim", err)
	}
	op.pending = false
	if items, err := c.executionRecoveries(ctx, saved.ID, "exec", "", true); err != nil || len(items) != 0 {
		t.Fatalf("recoveries: %v %v", items, err)
	}
	for range 2 {
		out, found, err := c.settledOutput(ctx, call)
		if err != nil || !found || out.Output.Text == nil || *out.Output.Text != "already completed" || op.calls.Load() != 0 {
			t.Fatalf("lost result: %v %v", found, err)
		}
		op.observed = false
	}
}

func TestVerifiedCommandLookupPublishesExitOnFirstReplay(t *testing.T) {
	op := &observedTool{countedHostTool: &countedHostTool{name: "command", permissionClass: publictool.PermissionCommand}, observed: true}
	reg := op.registration()
	reg.Tool = op
	c := newProgrammaticCore(t, &scriptedHostProvider{}, reg)
	saved, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	who := publictool.CallIdentity{SessionID: saved.ID, RunID: c.checkpoints.CheckpointID(saved.ID), AgentID: "lead", ExecutionID: "exec", InvocationID: "inv"}
	ctx := publictool.WithCallIdentity(t.Context(), who)
	rt, err := c.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	call := publicmodel.OutputFunctionCall{CallID: "c", Name: op.name, Arguments: "{}"}
	intent := toolIntent(who, call)
	intent.TargetFingerprint = c.registry.RecoveryBinding(ctx, call.Name, intent.Arguments).Fingerprint
	if _, created, err := c.invocations.StartToolInvocation(ctx, intent); !created || err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, found, err := c.settledOutput(ctx, call)
		if err != nil || !found || op.calls.Load() != 0 {
			t.Fatal("lost or repeated command", err)
		}
		events, err := rt.RecentRuntimeEvents(ctx, 1)
		if err != nil || len(events) != 1 || !events[0].Tool.Recovered || !events[0].ToolFailed() || events[0].CommandExitCode == nil || *events[0].CommandExitCode != 17 {
			t.Fatal("missing recovered exit", err)
		}
		op.observed = false
	}
}

func TestUnacknowledgedInputRequiresRecovery(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	s, err := client.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := publictool.CallIdentity{SessionID: s.ID, ExecutionID: "e", RunID: client.checkpoints.CheckpointID(s.ID), InvocationID: "input-1", AgentID: "lead"}
	ctx := publictool.WithCallIdentity(t.Context(), id)
	count := 0
	for range 2 {
		_, err = client.executeToolCall(ctx, publicmodel.OutputFunctionCall{Name: "command_input", CallID: "call", Arguments: "{}"}, tool.ExecutionBinding{}, func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
			count++
			return publicmodel.InputFunctionCallOutput{}, publictool.ErrOutcomeUnknown
		})
		var pending *ToolRecoveryRequiredError
		if !errors.As(err, &pending) || pending.InvocationID != id.InvocationID {
			t.Fatal(err)
		}
	}
	row, err := client.invocations.GetToolInvocationForSession(ctx, s.ID, id.InvocationID)
	if err != nil || row.Status != storage.ToolInvocationUnknown || count != 1 {
		t.Fatal(row.Status, count, err)
	}
}
