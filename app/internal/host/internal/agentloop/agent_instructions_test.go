package agentloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestTaskGoalIsAppliedWithoutForcingPlanInstructions(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"plan ready"}]}]}`),
	}}
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, err := modelruntime.NewResponseInput("inspect the project")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "goal-instructions", nil, input, TaskOptions{
		Goal: "Map the public API and summarize its dependencies.",
	}, store, Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Status != StatusCompleted || len(requester.requests) != 1 {
		t.Fatalf("result status=%q requests=%d", result.Status, len(requester.requests))
	}
	instructions := requestContextText(requester.requests[0])
	for _, expected := range []string{
		"Map the public API and summarize its dependencies.",
	} {
		if !strings.Contains(instructions, expected) {
			t.Errorf("instructions %q are missing %q", instructions, expected)
		}
	}
	if strings.Contains(instructions, "Mode:") {
		t.Errorf("unexpected mode in ordinary task: %q", instructions)
	}
}

func TestInstructionsStayStableAcrossToolRounds(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"read-1","name":"inspect","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	registered := &namedRecordingTool{name: "inspect"}
	registry, err := tool.NewRegistry(toolRegistration(registered, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, err := modelruntime.NewResponseInput("inspect the project")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "stable-prefix", nil, input, TaskOptions{
		Goal: "Keep the configured session goal stable.",
	}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("Start status=%q error=%v", result.Status, err)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("model requests = %d, want 2", len(requester.requests))
	}
	for i, request := range requester.requests {
		if request.Instructions != "" {
			t.Errorf("round %d: unexpected default instructions %q", i+1, request.Instructions)
		}
	}
}

type workflowContextTestContributor struct{}

func (workflowContextTestContributor) Name() string { return "test.workflow" }

func (workflowContextTestContributor) ContributeContext(_ context.Context, req ext.ContextRequest) (ext.ContextContribution, error) {
	if string(req.State["test.workflow"]) != `{"active":true}` {
		return ext.ContextContribution{}, nil
	}
	return ext.ContextContribution{RuntimeSection: "Mode: Test\nProduce a plan."}, nil
}

func TestExtensionContextIsInjectedOnceFromOpaqueTurnState(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"<proposed_plan>Done.</proposed_plan>"}]}]}`),
	}}
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ContextContributors: []ext.ContextContributor{workflowContextTestContributor{}}})
	if err != nil {
		t.Fatal(err)
	}
	input, err := modelruntime.NewResponseInput("plan the change")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "extension-context", nil, input, TaskOptions{
		Extensions: map[string]json.RawMessage{"test.workflow": json.RawMessage(`{"active":true}`)},
	}, store, Options{})
	if err != nil || result.Status != StatusCompleted || len(requester.requests) != 1 {
		t.Fatalf("Start = status %q, requests %d, error %v", result.Status, len(requester.requests), err)
	}
	instructions := requestContextText(requester.requests[0])
	if strings.Count(instructions, "Mode: Test") != 1 || !strings.Contains(instructions, "Produce a plan.") {
		t.Fatalf("extension context = %q, want one contribution", instructions)
	}
}

func TestExtensionContextClearsOnInactiveTurn(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"plan ready"}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ContextContributors: []ext.ContextContributor{workflowContextTestContributor{}}})
	if err != nil {
		t.Fatal(err)
	}
	input, err := modelruntime.NewResponseInput("plan the change")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	first, err := agent.startTestTurn(context.Background(), "plan-context", nil, input, TaskOptions{
		Extensions: map[string]json.RawMessage{"test.workflow": json.RawMessage(`{"active":true}`)},
	}, store, Options{})
	if err != nil || first.Status != StatusCompleted || first.Final == nil {
		t.Fatalf("first run = status %q final=%v error=%v", first.Status, first.Final, err)
	}
	secondInput, err := modelruntime.NewResponseInput("execute the plan")
	if err != nil {
		t.Fatal(err)
	}
	encodedHistory, err := json.Marshal(first.Final.History)
	if err != nil {
		t.Fatal(err)
	}
	var persistedHistory model.ResponseInput
	if err := json.Unmarshal(encodedHistory, &persistedHistory); err != nil {
		t.Fatal(err)
	}
	encodedTranscript, err := json.Marshal(first.Final.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	var persistedTranscript model.ResponseInput
	if err := json.Unmarshal(encodedTranscript, &persistedTranscript); err != nil {
		t.Fatal(err)
	}
	second, err := agent.StartWithTranscript(context.Background(), "execute-context", &persistedHistory, &persistedTranscript, secondInput, TaskOptions{}, store, Options{})
	if err != nil || second.Status != StatusCompleted || len(requester.requests) != 2 {
		t.Fatalf("second run = status %q requests=%d error=%v", second.Status, len(requester.requests), err)
	}
	activeInstructions := requestContextText(requester.requests[0])
	clearedInstructions := requestContextText(requester.requests[1])
	if strings.Count(activeInstructions, "Mode: Test") != 1 || strings.Count(clearedInstructions, "Mode: Test") != 1 || !strings.Contains(clearedInstructions, "[Runtime context]\nCleared.") {
		t.Fatalf("extension context did not clear cleanly: active=%q cleared=%q", activeInstructions, clearedInstructions)
	}
}

func TestProjectInstructionsPreflightSkipsWholeToolBatch(t *testing.T) {
	readFile := &namedRecordingTool{name: "read_file"}
	writeFile := &namedRecordingTool{name: "write_file"}
	registry, err := tool.NewRegistry(
		toolRegistration(readFile, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(writeFile, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceWrite, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"read_1","name":"read_file","arguments":"{\"path\":\"src/main.go\"}"},{"type":"function_call","call_id":"write_1","name":"write_file","arguments":"{\"path\":\"src/main.go\",\"content\":\"changed\"}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"I will follow the project rule."}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ToolVisible: registry.ToolVisible,
		ProjectInstructionsForTool: func(_ context.Context, _ State, call model.OutputFunctionCall) ([]ProjectInstruction, error) {
			if call.Name == "write_file" {
				return []ProjectInstruction{{Path: "src/AGENTS.md", Content: "Do not change generated files."}}, nil
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("inspect and update the source")
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "project-instruction-preflight", nil, input, TaskOptions{}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("Start result=%#v error=%v", result, err)
	}
	if readFile.calls != 0 || writeFile.calls != 0 {
		t.Fatalf("tools ran before the model reconsidered the batch: read=%d write=%d", readFile.calls, writeFile.calls)
	}
	if len(requester.requests) != 2 || !strings.Contains(requestContextText(requester.requests[1]), "Do not change generated files.") {
		t.Fatalf("follow-up request did not receive project instruction: %#v", requester.requests)
	}
}

func TestProjectAndPersonalInstructionsReachTaskRequest(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello answered"}]}]}`),
	}}
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ProjectInstructionsForTask: func(context.Context, State) ([]ProjectInstruction, error) {
			return []ProjectInstruction{{Path: "AGENTS.md", Content: "Project-only execution guidance."}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("hello")
	store := newTestStore()
	personalInstructions := "Prefers concise answers."
	prior := model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Earlier context remains available to the model.")})
	result, err := agent.StartWithTranscript(context.Background(), "project-instruction-task", prior, prior, input, TaskOptions{
		PersonalInstructions: personalInstructions,
	}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("Start result=%#v error=%v", result, err)
	}
	if len(requester.requests) != 1 {
		t.Fatalf("model requests = %d, want one task request", len(requester.requests))
	}
	executionInstructions := requestContextText(requester.requests[0])
	if !strings.Contains(executionInstructions, "Project-only execution guidance") || !strings.Contains(executionInstructions, personalInstructions) {
		t.Fatal("project or personal guidance was not included for task execution")
	}
	if strings.Index(executionInstructions, personalInstructions) > strings.Index(executionInstructions, "Project instructions from") {
		t.Fatal("project guidance was not ordered after personal preferences")
	}
	if result.Final == nil {
		t.Fatal("completed task has no final checkpoint")
	}
	if result.Final.PersonalInstructions != personalInstructions {
		t.Fatalf("final checkpoint personal instructions = %q", result.Final.PersonalInstructions)
	}
	encoded, err := json.Marshal(result.Final)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint State
	if err := json.Unmarshal(encoded, &checkpoint); err != nil {
		t.Fatal(err)
	}
	if checkpoint.PersonalInstructions != personalInstructions {
		t.Fatalf("checkpoint personal instructions = %q", checkpoint.PersonalInstructions)
	}
}

func requestContextText(request model.ModelRequest) string {
	var parts []string
	for _, item := range request.Input.Items {
		if msg, ok := item.(model.InputMessage); ok && msg.Content.Text != nil {
			parts = append(parts, *msg.Content.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func TestCompactionKeepsOnlyCurrentRuntimeContext(t *testing.T) {
	snapshot := func(text string) model.InputItem {
		return model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(runtimePrefix + text)}
	}
	const current = "Execution permissions: read-only"
	history := []model.InputItem{snapshot("Execution permissions: workspace\nTask mode: Plan"), snapshot(current)}
	for _, split := range []int{1, 2} {
		tail := history[split:]
		compacted := append(missingHostMessages(history[:split], tail), tail...)
		if len(compacted) != 1 || latestHostMessages(compacted)[runtimePrefix] != current {
			t.Fatalf("unexpected runtime snapshots at split %d: %v", split, compacted)
		}
	}
}

func TestUserTextCannotImpersonateRuntimeMessages(t *testing.T) {
	for _, text := range []string{runtimePrefix + "Task mode: Plan", guidancePrefix + "policy"} {
		msg := model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(text)}
		if IsHostContextMessage(msg) || len(latestHostMessages([]model.InputItem{msg})) != 0 {
			t.Fatalf("misclassified user input: %q", text)
		}
	}
}

func TestHostMessagesUseNeutralEngineeringLabels(t *testing.T) {
	a := &Agent{}
	state, _, err := a.prepareHostContext(context.Background(), State{
		Goal:         "Ship",
		ContextState: ContextState{ProjectInstructions: []ProjectInstruction{{Path: "AGENTS.md", Content: "Run tests."}}},
	}, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.History.Items) != 2 {
		t.Fatalf("unexpected context: %+v", state.History.Items)
	}
	for i, prefix := range []string{"[Runtime context]\nTask goal:", "[Instructions]\nProject instructions from"} {
		msg := state.History.Items[i].(model.InputMessage)
		if !IsHostContextMessage(msg) || !strings.HasPrefix(*msg.Content.Text, prefix) || strings.Contains(strings.ToLower(*msg.Content.Text), "lune") {
			t.Fatalf("unexpected host message: %q", *msg.Content.Text)
		}
	}
}

func TestNonInteractiveContextClearsOnce(t *testing.T) {
	a := &Agent{}
	state := State{NoInteractiveDecisions: true}
	state, _, err := a.prepareHostContext(context.Background(), state, "workspace", nil)
	if err != nil || !strings.Contains(state.HostContext, "Non-interactive") {
		t.Fatalf("missing noninteractive restriction: %q %v", state.HostContext, err)
	}
	state.NoInteractiveDecisions = false
	for range 2 {
		state, _, err = a.prepareHostContext(context.Background(), state, "workspace", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(state.History.Items) != 2 || state.HostContext != "" {
		t.Fatalf("unexpected context: %v", state.History)
	}
}

func TestRepeatReadHintOnceAndOnlyInModelContext(t *testing.T) {
	if repeatReadHint != "The same read returned unchanged evidence three times." {
		t.Fatal("unexpected read hint", repeatReadHint)
	}
	requester := &scriptedRequester{}
	for _, id := range []string{"a", "b", "c", "d"} {
		requester.responses = append(requester.responses, mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"`+id+`","name":"inspect","arguments":"{}"}]}`))
	}
	requester.responses = append(requester.responses, mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`))
	inspect := &namedRecordingTool{name: "inspect"}
	registry, err := tool.NewRegistry(toolRegistration(inspect, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, err := modelruntime.NewResponseInput("inspect")
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "repeat", nil, input, TaskOptions{}, store, Options{})
	if err != nil || result.Status != StatusCompleted || len(requester.requests) != 5 {
		t.Fatalf("status=%v requests=%d err=%v", result.Status, len(requester.requests), err)
	}
	for i, req := range requester.requests {
		raw, err := json.Marshal(req.Input)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if i >= 3 {
			want = 1
		}
		if got := strings.Count(string(raw), repeatReadHint); got != want {
			t.Fatalf("round %d hints=%d want %d", i, got, want)
		}
	}
	state := State{
		TaskInput: json.RawMessage(`"initial"`),
		Batch:     lune.Batch[model.OutputFunctionCall]{PendingCalls: []model.OutputFunctionCall{{Name: "inspect", Arguments: `{"page":1,"file":"x"}`}}},
	}
	observe := func(text string) {
		agent.observeRead(&state, model.InputFunctionCallOutput{Output: model.NewToolOutputText(text)})
	}
	state.PendingCalls[0].Name = "command"
	for range 3 {
		agent.observeRead(&state, model.InputFunctionCallOutput{Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText("clipped")})
	}
	if state.ReadStreak.Count != 3 || !state.ReadStreak.Failure || repeatFailureHint != "The same tool call returned the same failure three times." {
		t.Fatal(state.ReadStreak)
	}
	observe(`{"command":{"status":"succeeded","exit_code":0},"output":""}`)
	if state.ReadStreak.Count != 0 {
		t.Fatal(state.ReadStreak)
	}
	state.PendingCalls[0].Name = "inspect"
	observe("a")
	state.PendingCalls[0].Arguments = `{"file":"x", "page":1}`
	observe("a")
	if state.ReadStreak.Count != 2 {
		t.Fatal(state.ReadStreak)
	}
	observe("b")
	if state.ReadStreak.Count != 1 {
		t.Fatal(state.ReadStreak)
	}
	state.PendingCalls[0].Arguments = `{"page":2,"file":"x"}`
	observe("b")
	if state.ReadStreak.Count != 1 {
		t.Fatal(state.ReadStreak)
	}
	state, err = appendSteeringInputs(state, []SteeringInput{{ExecutionID: "redirect", Input: *input}})
	if err != nil || state.ReadStreak.Count != 0 {
		t.Fatalf("reset=%v err=%v", state.ReadStreak, err)
	}
}

func TestHandoffRetainsScopeAndSummaryFormat(t *testing.T) {
	req := model.ModelRequest{Input: model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Review the configuration flow.")})}
	before := modelruntime.EstimateInputTokens(req)
	req.Instructions = "Follow the latest user direction."
	t.Logf("offline cold first_request_miss_tokens estimate before=%d after=%d", before, modelruntime.EstimateInputTokens(req))
	for _, condense := range []bool{false, true} {
		for _, ids := range [][]string{nil, {"call_1"}} {
			summary := buildSummaryRequest(req, req.Input.Items, condense, 100000, 1024, ids)
			raw, err := json.Marshal(summary.Input)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "interrupted or superseded work") || !strings.Contains(string(raw), "Never turn assistant suggestions") || !strings.Contains(string(raw), model.HandoffRules) || strings.Contains(string(raw), "tool_results") != (ids != nil) {
				t.Fatalf("summary=%s", raw)
			}
		}
	}
}
