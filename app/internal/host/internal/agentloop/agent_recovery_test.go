package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestAgentResumesSelectedCategoryFromCheckpoint(t *testing.T) {
	readFile := &recordingTool{}
	registry, err := tool.NewRegistry(toolRegistration(
		readFile,
		modelruntime.ToolCategory{Name: "files", Description: "Workspace files."},
		modelruntime.ToolPermissionWorkspaceRead,
		true,
	))
	if err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"select_1","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"read_1","name":"read_file","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	store := newTestStore()
	input, err := modelruntime.NewResponseInput("read a file")
	if err != nil {
		t.Fatal(err)
	}
	agent.options.Execution.MaxSteps = 2
	paused, err := agent.startTestTurn(context.Background(), "category-recovery", nil, input, TaskOptions{}, store, Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if paused.Status != StatusBudget {
		t.Fatalf("paused status = %q, want budget checkpoint", paused.Status)
	}
	cp, err := store.Load(context.Background(), "category-recovery")
	if err != nil || !contains(cp.State.SelectedCategories, "files") {
		t.Fatalf("category lost: %v, %v", cp.State.SelectedCategories, err)
	}
	recoveredAgent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatalf("New recovery agent: %v", err)
	}
	recoveredAgent.options.Execution.MaxSteps = 100
	completed, err := recoveredAgent.Recover(context.Background(), "category-recovery", nil, store, Options{})
	if err != nil {
		t.Fatalf("Recover after reopen: %v", err)
	}
	if completed.Status != StatusCompleted || completed.Final == nil {
		t.Fatalf("recovered result = %#v, want completed task", completed)
	}
	if readFile.calls != 1 || len(requester.requests) != 3 {
		t.Fatalf("read_file calls=%d, model requests=%d; want one tool call and three requests", readFile.calls, len(requester.requests))
	}
	for _, index := range []int{1, 2} {
		got := strings.Join(toolNames(requester.requests[index].Tools), ",")
		want := modelruntime.CategorySelectorName + ",read_file"
		if got != want {
			t.Errorf("request %d visible tools = %q, want %q", index+1, got, want)
		}
	}
}

func TestAgentResumesAfterCancellation(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	requester := &cancelOnceRequester{started: make(chan struct{})}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	input, err := modelruntime.NewResponseInput("cancel then resume")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	options := Options{}
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan struct {
		result Result
		err    error
	}, 1)
	go func() {
		result, err := agent.startTestTurn(ctx, "cancel-poc", nil, input, TaskOptions{}, store, options)
		resultCh <- struct {
			result Result
			err    error
		}{result: result, err: err}
	}()
	<-requester.started
	cancel()
	interrupted := <-resultCh
	if !errors.Is(interrupted.err, context.Canceled) || interrupted.result.Status != StatusCancelled {
		t.Fatalf("interrupted result = %#v, error = %v", interrupted.result, interrupted.err)
	}

	cp, err := store.Load(t.Context(), "cancel-poc")
	if err != nil {
		t.Fatal(err)
	}
	for _, history := range []model.ResponseInput{cp.State.History, cp.State.Transcript} {
		data, err := json.Marshal(history)
		if err != nil || strings.Count(string(data), "cancel then resume") != 1 {
			t.Fatalf("interrupted input lost or duplicated: %s, %v", data, err)
		}
	}
	recovered, err := agent.Recover(context.Background(), "cancel-poc", nil, store, options)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if recovered.Status != StatusCompleted || requester.calls != 2 {
		t.Fatalf("recovered status=%q requests=%d, want completed after replay", recovered.Status, requester.calls)
	}
}

func TestToolInvocationUsesStableCallIDAcrossReplay(t *testing.T) {
	registered := &namedRecordingTool{name: "replay_tool"}
	registry, err := tool.NewRegistry(toolRegistration(registered, modelruntime.ToolCategory{}, modelruntime.ToolPermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"model-tool-call","name":"replay_tool","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	started := make(chan struct{})
	var mu sync.Mutex
	var toolCallIDs []string
	controllerCalls := 0
	registry.SetToolCallController(func(ctx context.Context, _ model.OutputFunctionCall, execute tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		mu.Lock()
		toolCallIDs = append(toolCallIDs, publictool.InvocationID(ctx))
		controllerCalls++
		call := controllerCalls
		mu.Unlock()
		if call == 1 {
			close(started)
			<-ctx.Done()
			return model.InputFunctionCallOutput{}, ctx.Err()
		}
		return execute(ctx)
	})
	input := model.NewResponseInputText("run and replay a tool")
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan struct {
		result Result
		err    error
	}, 1)
	go func() {
		result, runErr := agent.startTestTurn(ctx, "stable-tool-call-id", nil, input, TaskOptions{}, store, Options{})
		resultCh <- struct {
			result Result
			err    error
		}{result: result, err: runErr}
	}()
	<-started
	cancel()
	interrupted := <-resultCh
	if !errors.Is(interrupted.err, context.Canceled) || interrupted.result.Status != StatusCancelled {
		t.Fatalf("interrupted tool run = %#v, error=%v", interrupted.result, interrupted.err)
	}
	completed, err := agent.Recover(context.Background(), "stable-tool-call-id", nil, store, Options{})
	if err != nil || completed.Status != StatusCompleted {
		t.Fatalf("recovered tool run = %#v, error=%v", completed, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(toolCallIDs) != 2 || toolCallIDs[0] == "" || toolCallIDs[0] != toolCallIDs[1] {
		t.Fatalf("tool invocation identities across replay = %v", toolCallIDs)
	}
	if toolCallIDs[0] != "stable-tool-call-id:lead:r0:0:model-tool-call" {
		t.Fatalf("tool identities=%v", toolCallIDs)
	}
	if registered.calls != 1 {
		t.Fatalf("tool side effects = %d, want one after callback replay", registered.calls)
	}
}

func TestAgentResumesFromCheckpoint(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	requester := &cancelOnceRequester{started: make(chan struct{})}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	store := newTestStore()
	input, err := modelruntime.NewResponseInput([]map[string]any{{
		"type": "message", "role": "user", "content": []map[string]any{
			{"type": "input_text", "text": "persist this task"},
			{"type": "input_audio", "data": "audio-payload"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan struct {
		result Result
		err    error
	}, 1)
	go func() {
		result, runErr := agent.startTestTurn(ctx, "checkpoint-cancel", nil, input, TaskOptions{}, store, Options{})
		resultCh <- struct {
			result Result
			err    error
		}{result: result, err: runErr}
	}()
	<-requester.started
	cancel()
	interrupted := <-resultCh
	if !errors.Is(interrupted.err, context.Canceled) || interrupted.result.Status != StatusCancelled {
		t.Fatalf("interrupted result = %#v, error = %v", interrupted.result, interrupted.err)
	}
	recoveredAgent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatalf("New recovery agent: %v", err)
	}
	recovered, err := recoveredAgent.Recover(context.Background(), "checkpoint-cancel", nil, store, Options{})
	if err != nil {
		t.Fatalf("Recover after reopen: %v", err)
	}
	if recovered.Status != StatusCompleted || recovered.Final == nil || recovered.Final.FinalResponse == nil {
		t.Fatalf("recovered result = %#v, want completed final state", recovered)
	}
	if requester.calls != 2 {
		t.Fatalf("model requests = %d, want original call plus replay", requester.calls)
	}
	encoded, err := json.Marshal(recovered.Final.History)
	if err != nil {
		t.Fatal(err)
	}
	for _, preserved := range []string{"persist this task", "input_audio", "audio-payload"} {
		if !strings.Contains(string(encoded), preserved) {
			t.Fatalf("recovered history lost %q: %s", preserved, encoded)
		}
	}
}

type cancelOnceRequester struct {
	started chan struct{}
	calls   int
}

func (r *cancelOnceRequester) CreateResponse(ctx context.Context, _ model.ResponseRequest) (*model.Response, error) {
	r.calls++
	if r.calls == 1 {
		close(r.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return decodeResponse(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}]}`)
}

func TestForkPreservesInvocationIdentityAcrossSessionChanges(t *testing.T) {
	s := State{RunID: "parent", ExecutionID: "turn", InvocationScope: "turn"}
	call := model.OutputFunctionCall{CallID: "call"}
	id := toolInvocationID(s, 0, call)
	fork := RekeyForkState(s, "child", "forked")
	if got := toolInvocationID(fork, 0, call); got != id {
		t.Fatalf("copied receipt no longer matches: %q vs %q", id, got)
	}
}

func TestSkippedBatchConsumesApproval(t *testing.T) {
	for _, decision := range []publictool.ApprovalDecision{publictool.ApprovalAllowOnce, publictool.ApprovalAllowSession, publictool.ApprovalDeny} {
		for _, fail := range []bool{false, true} {
			ctx := t.Context()
			a, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{ProjectInstructionsForTool: func(context.Context, State, model.OutputFunctionCall) ([]ProjectInstruction, error) {
				if fail {
					return nil, errors.New("instruction lookup failed")
				}
				return []ProjectInstruction{{Path: "src/AGENTS.md", Content: "rule"}}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			call := streamReadCall("first")
			cp := Checkpoint{StepResult: StepResult{Wait: ToolApprovalContinuation, State: State{
				ToolBatch:     ToolBatch{PendingCalls: []model.OutputFunctionCall{call}},
				ApprovalState: ApprovalState{PendingApproval: &PendingToolApproval{CallID: call.CallID, Tool: call.Name, Arguments: json.RawMessage(call.Arguments)}},
			}}}
			if err := a.applyReply(&cp, mustMarshal(t, ToolApprovalResponse{Decision: decision})); err != nil {
				t.Fatal(err)
			}
			step, err := a.executeTool(ctx, cp.State)
			if err != nil {
				t.Fatal(err)
			}
			state := step.State
			if state.ApprovalDecision != "" || state.PendingApproval != nil || state.HasCalls() {
				t.Fatalf("retained %q after skipping batch (load error=%v)", decision, fail)
			}
		}
	}
}

func TestApprovalIsBoundToPendingCall(t *testing.T) {
	a, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	call := streamReadCall("new")
	cp := Checkpoint{StepResult: StepResult{Wait: ToolApprovalContinuation, State: State{
		ToolBatch:     ToolBatch{PendingCalls: []model.OutputFunctionCall{call}},
		ApprovalState: ApprovalState{PendingApproval: &PendingToolApproval{CallID: "old", Tool: call.Name}},
	}}}
	if err := a.applyReply(&cp, mustMarshal(t, ToolApprovalResponse{Decision: publictool.ApprovalAllowOnce})); err == nil {
		t.Fatal("accepted reply for another call")
	}
	s := cp.State

	s.ApprovalDecision = publictool.ApprovalAllowOnce
	if _, err := a.executeTool(t.Context(), s); err == nil {
		t.Fatal("executed with mismatched approval")
	}
	s.PendingApproval.CallID = call.CallID
	id := toolInvocationID(s, 0, call)
	if _, ok := tool.PreapprovedRequestFromContext(a.buildBusinessToolContext(t.Context(), s, id)); !ok {
		t.Fatal("missing matching approval")
	}
	if _, ok := tool.PreapprovedRequestFromContext(a.buildBusinessToolContext(t.Context(), s, id+"-other")); ok {
		t.Fatal("approval leaked to a different invocation")
	}
}

func TestCallIDFenceSurvivesCheckpoint(t *testing.T) {
	ctx := t.Context()
	call := streamReadCall("once")
	response := &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{call}}
	requester := &scriptedRequester{responses: []*model.Response{response, response}}
	agent, err := newTestAgent(requester, streamRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	agent.options.Execution.MaxSteps = 2
	result, err := agent.startTestTurn(ctx, "review", nil, model.NewResponseInputText("read"), TaskOptions{}, store, Options{})
	if err != nil || result.Status != StatusBudget {
		t.Fatalf("pause: %v %v", result.Status, err)
	}
	cp, err := store.Load(ctx, "review")
	if err != nil || !cp.State.SeenCallIDs[call.CallID] || cp.State.HasCalls() {
		t.Fatalf("missing completed call ID: %v", err)
	}
	result, err = agent.Recover(ctx, "review", nil, store, Options{})
	if err != nil || result.Final == nil || !strings.Contains(result.Final.TaskError, "duplicate tool call ID") {
		t.Fatalf("replay: %+v %v", result, err)
	}
}
