package session

import (
	"context"
	"encoding/json"
	"testing"
)

func TestToolInvocationUnknownOutcomeRequiresExplicitResolution(t *testing.T) {
	store, path := openTestStore(t)
	ctx := context.Background()
	initial := ToolInvocation{
		RunID: "run-1", InvocationID: "tool-1", SessionID: "session-1", ExecutionID: "execution-1", AgentID: "lead",
		CallID: "call-1", Name: "command", Arguments: json.RawMessage(`{"command":"touch marker"}`),
		TargetFingerprint: "device-A", RetryAllowed: true,
	}
	recorded, created, err := store.StartToolInvocation(ctx, initial)
	if err != nil || !created || recorded.Status != ToolInvocationRunning {
		t.Fatalf("StartToolInvocation = %#v, created=%v, err=%v", recorded, created, err)
	}
	if err := store.MarkToolInvocationUnknown(ctx, initial.RunID, initial.InvocationID); err != nil {
		t.Fatalf("MarkToolInvocationUnknown: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pending, err := store.PendingToolInvocations(ctx, initial.SessionID, initial.ExecutionID)
	if err != nil || len(pending) != 1 || !pending[0].RetryAllowed || pending[0].TargetFingerprint != initial.TargetFingerprint {
		t.Fatal("lost admission evidence after restart", err)
	}
	changed := initial
	changed.TargetFingerprint, changed.RetryAllowed = "device-B", false
	prior, created, err := store.StartToolInvocation(ctx, changed)
	if err != nil || created || !prior.RetryAllowed || prior.TargetFingerprint != initial.TargetFingerprint {
		t.Fatal("retry rewrote original admission", err)
	}
	if err := store.ClaimToolInvocationRetry(ctx, initial.RunID, initial.InvocationID); err == nil {
		t.Fatal("claimed a retry before the host resolved the unknown outcome")
	}
	if err := store.ResolveToolInvocation(ctx, initial.SessionID, initial.RunID, initial.InvocationID, ToolInvocationRetry, nil, nil); err != nil {
		t.Fatalf("ResolveToolInvocation retry: %v", err)
	}
	if err := store.ClaimToolInvocationRetry(ctx, initial.RunID, initial.InvocationID); err != nil {
		t.Fatalf("ClaimToolInvocationRetry: %v", err)
	}
	output := json.RawMessage(`{"call_id":"call-1","output":"done"}`)
	if err := store.SaveToolInvocationOutput(ctx, initial.RunID, initial.InvocationID, ToolInvocationCompleted, output, nil, []byte(`{}`)); err != nil {
		t.Fatalf("SaveToolInvocationOutput: %v", err)
	}
	replayed, created, err := store.StartToolInvocation(ctx, initial)
	if err != nil || created || replayed.Status != ToolInvocationCompleted || string(replayed.Output) != string(output) {
		t.Fatalf("replayed invocation = %#v, created=%v, err=%v", replayed, created, err)
	}
}

func TestToolInvocationCanBeResolvedWithoutExecution(t *testing.T) {
	for _, status := range []string{ToolInvocationSkipped, ToolInvocationResolved} {
		t.Run(status, func(t *testing.T) {
			store, _ := openTestStore(t)
			ctx := context.Background()
			initial := ToolInvocation{
				RunID: "run-2", InvocationID: "tool-2", SessionID: "session-2", ExecutionID: "execution-2", AgentID: "lead",
				CallID: "call-2", Name: "mcp__server__write", Arguments: json.RawMessage(`{}`),
			}
			if _, _, err := store.StartToolInvocation(ctx, initial); err != nil {
				t.Fatal(err)
			}
			if err := store.MarkToolInvocationUnknown(ctx, initial.RunID, initial.InvocationID); err != nil {
				t.Fatal(err)
			}
			output := json.RawMessage(`{"call_id":"call-2","output":"supplied"}`)
			if err := store.ResolveToolInvocation(ctx, initial.SessionID, initial.RunID, initial.InvocationID, status, output, []byte(`{}`)); err != nil {
				t.Fatalf("ResolveToolInvocation result: %v", err)
			}
			if err := store.ResolveToolInvocation(ctx, initial.SessionID, initial.RunID, initial.InvocationID, ToolInvocationRetry, nil, nil); err == nil {
				t.Fatal("resolved result overwritten")
			}
			stored, created, err := store.StartToolInvocation(ctx, initial)
			if err != nil || created || stored.Status != status || string(stored.Output) != string(output) {
				t.Fatalf("supplied invocation = %#v, created=%v, err=%v", stored, created, err)
			}
		})
	}
}

func TestToolInvocationRetryCanReturnToUnknownForLegacyRecovery(t *testing.T) {
	store, _ := openTestStore(t)
	ctx := context.Background()
	initial := ToolInvocation{
		RunID: "run-retry", InvocationID: "tool-retry", SessionID: "session-retry", ExecutionID: "execution-retry", AgentID: "lead",
		CallID: "call-retry", Name: "write_file", Arguments: json.RawMessage(`{}`),
	}
	if _, _, err := store.StartToolInvocation(ctx, initial); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkToolInvocationUnknown(ctx, initial.RunID, initial.InvocationID); err != nil {
		t.Fatal(err)
	}
	if err := store.ResolveToolInvocation(ctx, initial.SessionID, initial.RunID, initial.InvocationID, ToolInvocationRetry, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkToolInvocationUnknown(ctx, initial.RunID, initial.InvocationID); err != nil {
		t.Fatalf("MarkToolInvocationUnknown from retry: %v", err)
	}
	record, err := store.GetToolInvocation(ctx, initial.RunID, initial.InvocationID)
	if err != nil || record.Status != ToolInvocationUnknown {
		t.Fatalf("reopened retry = %#v, err=%v; want unknown", record, err)
	}
}
