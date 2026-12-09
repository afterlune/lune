package agentgraph

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

func TestDiscoveredToolsAndRequestPrefixSurviveNextTask(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	command := &namedRecordingTool{name: "command"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, model.ToolCategory{Name: "files", Description: "Files"}, model.ToolPermissionWorkspaceRead, true),
		toolRegistration(command, model.ToolCategory{Name: "command", Description: "Commands"}, model.ToolPermissionCommand, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"a","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"b","name":"select_tool_category","arguments":"{\"category\":\"command\"}"}]}`),
		teamTextResponse("done"), teamTextResponse("next"),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{Provider: "test", Model: "test", CurrentPermissionMode: func() string { return "full-access" }})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	_, result, err := agent.Start(context.Background(), "session", nil, model.NewResponseInputText("first"), TaskOptions{ExecutionID: "first"}, store, graph.Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("first: %v", err)
	}
	first := *result.Final
	if err := store.Delete(context.Background(), "session"); err != nil {
		t.Fatal(err)
	}
	_, result, err = agent.StartWithTranscript(context.Background(), "session", &first.History, &first.Transcript, model.NewResponseInputText("second"), TaskOptions{ExecutionID: "second", Conversation: first.ConversationState()}, store, graph.Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("second: %v", err)
	}
	if len(requester.requests) != 4 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	if !reflect.DeepEqual(toolNames(requester.requests[2].Tools), toolNames(requester.requests[3].Tools)) {
		t.Fatal("next task lost discovered tools")
	}
	if !contains(toolNames(requester.requests[2].Tools), "read_file") || !contains(toolNames(requester.requests[2].Tools), "command") {
		t.Fatal("category replacement remains")
	}
	if requester.requests[0].Instructions != requester.requests[3].Instructions {
		t.Fatal("instructions changed across tasks")
	}
	if countHostMessages(result.Final.History) != 1 {
		t.Fatal("unchanged context was inserted twice")
	}
	if countHostMessages(result.Final.Transcript) != 0 {
		t.Fatal("host context leaked into transcript")
	}
	if len(result.Final.LastRequest.Changes) != 0 {
		t.Fatalf("unexpected local changes: %v", result.Final.LastRequest.Changes)
	}
}

func TestAutomaticDiscoveryPreservesPermissionsAndArguments(t *testing.T) {
	for _, tc := range []struct {
		mode             tool.PermissionMode
		plan, approve    bool
		calls, approvals int
	}{
		{tool.PermissionModeReadOnly, false, true, 0, 0},
		{tool.PermissionModeWorkspace, false, true, 1, 0},
		{tool.PermissionModeAuto, false, true, 1, 0},
		{tool.PermissionModeFullAccess, false, true, 1, 0},
		{tool.PermissionModeFullAccess, true, true, 0, 0},
	} {
		t.Run(string(tc.mode)+map[bool]string{true: "-plan", false: ""}[tc.plan]+map[bool]string{true: "-allow", false: "-deny"}[tc.approve], func(t *testing.T) {
			writer := &argumentRecordingTool{namedRecordingTool: namedRecordingTool{name: "write_file"}}
			registry, _ := tool.NewRegistry(toolRegistration(writer, model.ToolCategory{Name: "files", Description: "Files"}, model.ToolPermissionWorkspaceWrite, false))
			defer registry.Close()
			registry.SetPermissionMode(tc.mode)
			approvals := 0
			registry.SetPermissionApprovalHandler(func(context.Context, tool.PermissionRequest) bool { approvals++; return tc.approve })
			arguments := `{"content":"original generated content"}`
			encoded, _ := json.Marshal(arguments)
			requester := &scriptedRequester{responses: []*model.Response{
				mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"original-call","name":"write_file","arguments":`+string(encoded)+`}]}`), teamTextResponse("done"),
			}}
			agent, err := NewWithOptions(requester, registry, AgentOptions{ToolVisibleForMode: registry.ToolVisibleForMode, ToolReadOnly: func(string) bool { return false }})
			if err != nil {
				t.Fatal(err)
			}
			store, _ := memory.New[State](graph.JSONClone[State])
			_, result, err := agent.Start(context.Background(), "run", nil, model.NewResponseInputText("write"), TaskOptions{PlanMode: tc.plan}, store, graph.Options{})
			if err != nil || result.Status != graph.StatusCompleted {
				t.Fatalf("run: %v %s", err, result.Status)
			}
			if writer.calls != tc.calls || approvals != tc.approvals {
				t.Fatalf("calls=%d approvals=%d", writer.calls, approvals)
			}
			if tc.calls > 0 && writer.arguments != arguments {
				t.Fatalf("arguments changed: %#v", writer.arguments)
			}
		})
	}
}

func TestHostSnapshotsAppendOnModeAndProjectChanges(t *testing.T) {
	registry, _ := tool.NewRegistry()
	defer registry.Close()
	agent, _ := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{})
	state, _ := initialState(nil, nil, model.NewResponseInputText("request"))
	state.ContextAtTaskStart = true
	var err error
	state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	first := state.History.Items[0]
	state.PlanMode = true
	state.ProjectInstructions = []ProjectInstruction{{Path: "AGENTS.md", Content: "new rule"}}
	state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if countHostMessages(state.History) != 2 || !reflect.DeepEqual(first, state.History.Items[0]) {
		t.Fatal("snapshot rewrote prefix or reloaded memory")
	}
	if !strings.Contains(state.HostContext, "new rule") || !strings.Contains(state.HostContext, "Current interaction mode: Plan.") {
		t.Fatal("snapshot lost current guidance")
	}
	state.PlanMode = false
	state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state.HostContext, "Current interaction mode: Normal (not Plan).") {
		t.Fatalf("normal-mode snapshot = %q, want explicit current mode", state.HostContext)
	}
	// Simulate compaction losing the newest snapshot while retaining an older
	// matching snapshot followed by a conflicting mode snapshot.
	state.History = *model.NewResponseInputItems(hostContextMessage(state.HostContext), hostContextMessage("outdated mode"))
	state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hasHostContext(state.History, state.HostContext) || countHostMessages(state.History) != 3 {
		t.Fatal("older snapshot suppressed current mode restoration")
	}
}

func TestAppendOnlyToolDiscoveryKeepsTopLevelPrefixStable(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	web := &namedRecordingTool{name: "web_search"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, model.ToolCategory{Name: "files", Description: "Files"}, model.ToolPermissionWorkspaceRead, true),
		toolRegistration(web, model.ToolCategory{Name: "web", Description: "Web"}, model.ToolPermissionNetwork, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{
		cacheCapabilities: model.PromptCacheCapabilities{Key: true, SessionAffinity: true, AppendOnlyTools: true},
		responses: []*model.Response{
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"select","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"read","name":"read_file","arguments":"{}"}]}`),
			teamTextResponse("done"),
		},
	}
	requester.responses[0].PromptCacheTurnState = "turn-1"
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "openai", Protocol: "responses", Model: "gpt-test",
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	_, result, err := agent.Start(context.Background(), "cache-tools", nil, model.NewResponseInputText("read a file"), TaskOptions{ExecutionID: "cache-tools"}, store, graph.Options{})
	if err != nil || result.Status != graph.StatusCompleted {
		t.Fatalf("run: status=%s error=%v", result.Status, err)
	}
	if len(requester.requests) != 3 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	firstTools := toolNames(requester.requests[0].Tools)
	for index, request := range requester.requests {
		if got := toolNames(request.Tools); !reflect.DeepEqual(got, firstTools) {
			t.Fatalf("request %d changed top-level tools: %v != %v", index+1, got, firstTools)
		}
		if request.ToolChoice == nil || request.ToolChoice.Allowed == nil {
			t.Fatalf("request %d missing allowed_tools", index+1)
		}
	}
	if len(requester.requests[1].Input.Items) < 2 {
		t.Fatal("second request did not append tool discovery context")
	}
	if requester.requests[1].PromptCache == nil || requester.requests[1].PromptCache.TurnState != "turn-1" {
		t.Fatalf("second request turn state = %#v", requester.requests[1].PromptCache)
	}
	additional, ok := requester.requests[1].Input.Items[len(requester.requests[1].Input.Items)-1].(model.InputAdditionalTools)
	if !ok || len(additional.Tools) != 1 || additional.Tools[0].(model.FunctionTool).Name != "read_file" {
		t.Fatalf("additional tools = %#v", requester.requests[1].Input.Items)
	}
	additionalCount := 0
	for _, item := range requester.requests[2].Input.Items {
		if _, ok := item.(model.InputAdditionalTools); ok {
			additionalCount++
		}
	}
	if additionalCount != 1 {
		t.Fatalf("additional tool item count = %d, want 1", additionalCount)
	}
	allowed := requester.requests[1].ToolChoice.Allowed.Tools
	if len(allowed) != 2 || allowed[0].Name != model.CategorySelectorName || allowed[1].Name != "read_file" {
		t.Fatalf("allowed tools = %#v", allowed)
	}
}

func TestCompactionRestoresAppendOnlyToolAdditions(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, model.ToolCategory{Name: "files", Description: "Files"}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	agent, err := NewWithOptions(&scriptedRequester{}, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	state := State{
		RunID: "compact-tools", AgentID: "lead", SelectedCategories: []string{"files"},
		AppendOnlyTools: true, PermissionOverride: string(tool.PermissionModeFullAccess),
		History: model.ResponseInput{Items: []model.InputItem{
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("read")},
		}},
	}
	request := model.ModelRequest{Input: &state.History}
	compacted, updated, changed, err := agent.applyCompactionResult(state, request, "local", "threshold", CompactionResult{
		Compacted: true, Items: state.History.Items,
	})
	if err != nil || !changed {
		t.Fatalf("compaction changed=%v error=%v", changed, err)
	}
	if len(updated.Input.Items) != 2 {
		t.Fatalf("compacted request items = %#v", updated.Input.Items)
	}
	additional, ok := compacted.History.Items[1].(model.InputAdditionalTools)
	if !ok || len(additional.Tools) != 1 {
		t.Fatalf("restored additions = %#v", compacted.History.Items)
	}
}

func countHostMessages(input model.ResponseInput) int {
	count := 0
	for _, item := range input.Items {
		if msg, ok := item.(model.InputMessage); ok && IsHostContextMessage(msg) {
			count++
		}
	}
	return count
}

type argumentRecordingTool struct {
	namedRecordingTool
	arguments string
}

func (t *argumentRecordingTool) Run(ctx context.Context, arguments json.RawMessage) tool.Result {
	t.arguments = string(arguments)
	return t.namedRecordingTool.Run(ctx, arguments)
}
