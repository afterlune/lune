package agentloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type suspendTestTool struct {
	name     string
	waitID   string
	kind     string
	reason   string
	resumeAt *time.Time
	metadata json.RawMessage
	calls    int
}

func (t *suspendTestTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *suspendTestTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls++
	return tool.Result{Err: &publictool.SuspendError{
		WaitID:   t.waitID,
		Kind:     t.kind,
		Reason:   t.reason,
		ResumeAt: t.resumeAt,
		Metadata: t.metadata,
	}}
}

func TestAgentLoopExternalWaitSuspendsResumesAndAppliesC9Budget(t *testing.T) {
	resumeAt := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	suspendTool := &suspendTestTool{
		name:     "start_job",
		waitID:   "job-1",
		kind:     "webhook",
		reason:   "waiting for remote webhook",
		resumeAt: &resumeAt,
		metadata: json.RawMessage(`{"callback":"https://hooks.example/job-1"}`),
	}
	registry, err := tool.NewRegistry(
		toolRegistration(suspendTool, modelruntime.ToolCategory{}, modelruntime.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeFullAccess)

	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"call-1","name":"start_job","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"job finished"}]}]}`),
	}}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := modelruntime.NewResponseInput("run async job")
	store := newTestStore()

	waitRes, err := agent.startTestTurn(context.Background(), "ext-wait-1", nil, input, TaskOptions{}, store, Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if waitRes.Status != StatusWaiting {
		t.Fatalf("status = %v, want StatusWaiting", waitRes.Status)
	}
	cp, err := store.Load(context.Background(), "ext-wait-1")
	if err != nil || cp.Wait != ExternalWaitContinuation {
		t.Fatalf("checkpoint %v %v", cp.Wait, err)
	}
	waitState := cp.State
	if waitState.PendingExternalWait == nil || waitState.PendingExternalWait.WaitID != "job-1" || waitState.PendingExternalWait.Kind != "webhook" {
		t.Fatalf("PendingExternalWait = %#v", waitState.PendingExternalWait)
	}

	// Supply oversized output (>50 KB) to verify the tool output budget also truncates external wait results.
	oversized := strings.Repeat("Z", 80*1024)
	payload, err := json.Marshal(ExternalWaitResponse{
		WaitID: "job-1",
		Output: oversized,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply := storage.ResumeInput{SessionID: "s", RunID: cp.State.RunID, InvocationID: cp.State.ExecutionID, CallID: cp.WaitID(), Payload: payload}
	if _, err := store.Store.(storage.SessionStore).PutResumeInput(context.Background(), storage.CheckpointRef{SessionID: "s", RunID: cp.State.RunID, ExecutionID: cp.State.ExecutionID, Revision: cp.Revision}, reply); err != nil {
		t.Fatal(err)
	}
	agent.options.SettledOutput = func(context.Context, model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error) {
		return model.InputFunctionCallOutput{}, false, &publictool.SuspendError{WaitID: "job-1", Kind: "webhook"}
	}
	resumed, err := agent.Recover(context.Background(), reply.RunID, &reply, store, Options{})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != StatusCompleted || suspendTool.calls != 1 {
		t.Fatalf("resumed = %#v, calls = %d", resumed, suspendTool.calls)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requester.requests))
	}
	encodedSecond, _ := json.Marshal(requester.requests[1].Input)
	if len(encodedSecond) >= len(oversized) {
		t.Fatalf("oversized external wait output was not C9-budgeted (request len=%d, raw len=%d)", len(encodedSecond), len(oversized))
	}
}

func TestExternalReplyBindsOriginalCall(t *testing.T) {
	call := streamReadCall("one")
	var a Agent
	var cp Checkpoint
	cp.Wait = ExternalWaitContinuation
	cp.State.PendingCalls = []model.OutputFunctionCall{call}
	cp.State.PendingExternalWait = &PendingExternalWait{WaitID: "job", CallID: call.CallID, Tool: call.Name}
	for _, id := range []string{"", "stale"} {
		data, _ := json.Marshal(ExternalWaitResponse{WaitID: id})
		if a.applyReply(t.Context(), &cp, data) == nil {
			t.Fatal("accepted stale wait")
		}
	}
	data, _ := json.Marshal(ExternalWaitResponse{WaitID: "job"})
	cp.State.PendingCalls[0].CallID = "two"
	if a.applyReply(t.Context(), &cp, data) == nil {
		t.Fatal("accepted wrong call")
	}
	cp.State.PendingCalls[0] = call
	if err := a.applyReply(t.Context(), &cp, data); err != nil {
		t.Fatal(err)
	}
	cp.State.PendingCalls[0].Name = "changed"
	if _, err := a.executeTool(t.Context(), cp.State); err == nil {
		t.Fatal("resumed wrong tool")
	}
	cp.State = State{}
	cp.State.PendingExternalWait = &PendingExternalWait{WaitID: "job"}
	if err := a.applyReply(t.Context(), &cp, data); err != nil || cp.State.PendingExternalWait != nil {
		t.Fatalf("finalizer: %v", err)
	}
}
