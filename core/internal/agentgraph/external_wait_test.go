package agentgraph

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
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

func TestAgentGraphExternalWaitSuspendsResumesAndAppliesC9Budget(t *testing.T) {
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
		toolRegistration(suspendTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeFullAccess)

	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"call-1","name":"start_job","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"job finished"}]}]}`),
	}}
	agent, err := New(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := model.NewResponseInput("run async job")
	store, _ := memory.New[State](graph.JSONClone[State])

	exec, waitRes, err := agent.Start(context.Background(), "ext-wait-1", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if waitRes.Status != graph.StatusWaiting {
		t.Fatalf("status = %v, want StatusWaiting", waitRes.Status)
	}
	pending := exec.Pending()
	if len(pending) != 1 || pending[0].Continuation != ExternalWaitContinuation {
		t.Fatalf("pending = %#v, want ExternalWaitContinuation", pending)
	}
	cp, err := exec.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	waitState := cp.Invocations[0].State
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
	_, resumed, err := agent.Resume(context.Background(), cp, []graph.ResumeInput{{
		InvocationID: pending[0].InvocationID,
		CallID:       pending[0].CallID,
		Payload:      payload,
	}}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != graph.StatusCompleted || suspendTool.calls != 1 {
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

func TestAgentGraphSubagentBranchSupportsExternalWait(t *testing.T) {
	suspendTool := &suspendTestTool{
		name:   "sub_wait",
		waitID: "sub-job-1",
		kind:   "timer",
		reason: "waiting in subagent",
	}
	registry, err := tool.NewRegistry(
		toolRegistration(suspendTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeFullAccess)

	subReq := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"sc-1","name":"sub_wait","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"worker resumed ok"}]}]}`),
	}}
	team := &nestedTeamExecutor{
		profiles: map[string]model.ModelProfile{
			"lead": {Provider: "p", Model: "lead-m"},
			"sub":  {Provider: "p", Model: "sub-m"},
		},
		requesters: map[string]Requester{"lead/w1": subReq},
	}
	leadReq := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"t1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"w1\",\"model\":\"sub\",\"task\":\"wait externally\"}]}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"lead finished"}]}]}`),
	}}
	agent, err := NewWithOptions(leadReq, registry, AgentOptions{
		ID: "lead", Profile: "lead", Provider: "p", Model: "lead-m", Team: team,
		Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	input, _ := model.NewResponseInput("delegate waiting subagent")
	store, _ := memory.New[State](graph.JSONClone[State])
	exec, res, err := agent.Start(context.Background(), "sub-ext-wait", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if res.Status != graph.StatusWaiting {
		t.Fatalf("status = %v, want StatusWaiting", res.Status)
	}
	pending := exec.Pending()
	if len(pending) != 1 || pending[0].Continuation != ExternalWaitContinuation {
		t.Fatalf("pending = %#v, want ExternalWaitContinuation", pending)
	}
	cp, _ := exec.Checkpoint()
	payload, _ := json.Marshal(ExternalWaitResponse{WaitID: "sub-job-1", Output: "timer fired"})
	_, finalRes, err := agent.Resume(context.Background(), cp, []graph.ResumeInput{{
		InvocationID: pending[0].InvocationID,
		CallID:       pending[0].CallID,
		Payload:      payload,
	}}, store, graph.Options{})
	if err != nil || finalRes.Status != graph.StatusCompleted {
		t.Fatalf("Resume = %#v, err=%v", finalRes, err)
	}
}
