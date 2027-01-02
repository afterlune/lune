package agentloop

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestPromptCacheHintScope(t *testing.T) {
	state := State{RunID: "session", ExecutionID: "task", AgentID: "lead", Provider: "host", PromptCacheTurnState: "route"}
	request := model.ModelRequest{Model: "model", Input: model.NewResponseInputText("hello")}
	affinity := model.PromptCacheCapabilities{Key: true, SessionAffinity: true}
	original := requestPromptCacheHint(state, request, affinity)
	if original.Key == "" || original.ThreadID == "" || original.TurnState != "route" || original.PrefixItems != 0 {
		t.Fatalf("affinity hint = %+v", original)
	}
	if got := requestPromptCacheHint(state, request, model.PromptCacheCapabilities{}); got != nil {
		t.Fatalf("base protocol hint = %+v", got)
	}
	if got := requestPromptCacheHint(state, request, model.PromptCacheCapabilities{Key: true}); *got != (model.PromptCacheHint{Key: original.Key}) {
		t.Fatalf("cache key hint = %+v", got)
	}
	if got := requestPromptCacheHint(state, request, model.PromptCacheCapabilities{SharedPrefix: true}); *got != (model.PromptCacheHint{PrefixItems: 1}) {
		t.Fatalf("shared prefix hint = %+v", got)
	}
	state.AgentID = "child"
	if got := requestPromptCacheHint(state, request, affinity); got.Key != original.Key || got.ThreadID == original.ThreadID {
		t.Fatalf("thread scope = %+v", got)
	}
}

func TestDiscoveredToolsAndRequestPrefixSurviveNextTask(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	command := &namedRecordingTool{name: "command"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(command, modelruntime.ToolCategory{Name: "command", Description: "Commands"}, publictool.PermissionCommand, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"a","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"b","name":"select_tool_category","arguments":"{\"category\":\"command\"}"}]}`),
		subagentTextResponse("done"), subagentTextResponse("next"),
	}}
	requester.cacheCapabilities = model.PromptCacheCapabilities{Key: true, SessionAffinity: true}
	requester.responses[0].PromptCacheTurnState = "first-task"
	agent, err := NewWithOptions(requester, registry, AgentOptions{Provider: "test", Model: "test", CurrentPermissionMode: func() string { return "full-access" }})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "session", nil, model.NewResponseInputText("first"), TaskOptions{ExecutionID: "first"}, store, Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("first: %v", err)
	}
	first := *result.Final
	if err := store.Delete(context.Background(), "session"); err != nil {
		t.Fatal(err)
	}
	result, err = agent.StartWithTranscript(context.Background(), "session", &first.History, &first.Transcript, model.NewResponseInputText("second"), TaskOptions{ExecutionID: "second", Conversation: first.ConversationState()}, store, Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("second: %v", err)
	}
	if len(requester.requests) != 4 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	before, after := requester.requests[2].PromptCache, requester.requests[3].PromptCache
	if before.TurnState != "first-task" || after.TurnState != "" || before.Key != after.Key || before.ThreadID != after.ThreadID {
		t.Fatalf("unexpected routing across turns: %+v -> %+v", before, after)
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
	if countHostMessages(result.Final.History) != 0 {
		t.Fatal("ordinary session received unsolicited host context")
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
		calls, approvals int
	}{
		{tool.PermissionModeReadOnly, 0, 0},
		{tool.PermissionModeWorkspace, 1, 0},
		{tool.PermissionModeFullAccess, 1, 0},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			writer := &argumentRecordingTool{namedRecordingTool: namedRecordingTool{name: "write_file"}}
			registry, _ := tool.NewRegistry(toolRegistration(writer, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceWrite, false))
			defer registry.Close()
			registry.SetPermissionMode(tc.mode)
			approvals := 0
			registry.SetPermissionApprovalDecisionHandler(func(context.Context, tool.PermissionRequest) tool.ApprovalDecision {
				approvals++
				return tool.ApprovalAllowSession
			})
			arguments := `{"content":"original generated content"}`
			encoded, _ := json.Marshal(arguments)
			requester := &scriptedRequester{responses: []*model.Response{
				mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"original-call","name":"write_file","arguments":`+string(encoded)+`}]}`), subagentTextResponse("done"),
			}}
			agent, err := NewWithOptions(requester, registry, AgentOptions{ToolVisibleForMode: registry.ToolVisibleForMode, ToolReadOnly: func(string) bool { return false }})
			if err != nil {
				t.Fatal(err)
			}
			store := newTestStore()
			result, err := agent.startTestTurn(context.Background(), "run", nil, model.NewResponseInputText("write"), TaskOptions{}, store, Options{})
			if err != nil || result.Status != StatusCompleted {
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
	state, _ := initialState(nil, nil, model.NewResponseInputText("request"), storage.ConversationPrefix{})
	state.ContextAtTaskStart = true
	var err error
	state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
	if err != nil {
		t.Fatal(err)
	}
	if countHostMessages(state.History) != 0 {
		t.Fatal("ordinary task injected context")
	}
	prepare := func() {
		t.Helper()
		state, _, err = agent.prepareHostContext(context.Background(), state, "read-only", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	state.Goal = "Ship"
	state.ProjectInstructions = []ProjectInstruction{{Path: "AGENTS.md", Content: "new rule"}}
	state.PersonalInstructions = "user preference"
	prepare()
	prefix := append([]model.InputItem(nil), state.History.Items...)
	prepare()
	if !reflect.DeepEqual(prefix, state.History.Items[:len(prefix)]) || countHostMessages(state.History) != 2 {
		t.Fatal("prefix changed or reminder repeated instructions")
	}
	for _, text := range []string{"new rule", "user preference"} {
		if strings.Count(string(mustMarshal(t, state.History)), text) != 1 {
			t.Fatalf("missing or repeated %q", text)
		}
	}
	tail := state.History.Items[len(state.History.Items)-1:]
	restored := missingHostMessages(state.History.Items[:len(state.History.Items)-1], tail)
	if len(restored) != 1 || !strings.Contains(string(mustMarshal(t, restored)), "Ship") {
		t.Fatalf("missing guidance: %v", restored)
	}
	state.History = *model.NewResponseInputItems(append(restored, tail...)...)
	prepare()
	if countHostMessages(state.History) != 2 {
		t.Fatal("compaction repeated snapshots")
	}
}

func TestAppendOnlyToolDiscoveryKeepsTopLevelPrefixStable(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	web := &namedRecordingTool{name: "web_search"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(web, modelruntime.ToolCategory{Name: "web", Description: "Web"}, publictool.PermissionNetwork, true),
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
			subagentTextResponse("done"),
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
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "cache-tools", nil, model.NewResponseInputText("read a file"), TaskOptions{ExecutionID: "cache-tools"}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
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
		if request.ToolChoice == nil || request.ToolChoice.Mode == nil || *request.ToolChoice.Mode != "auto" {
			t.Fatalf("request %d did not preserve automatic tool choice", index+1)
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
}

func TestCategorySelectionMatchesDeclaredAliasesWithoutFallingBackToWholeCategory(t *testing.T) {
	search := &namedRecordingTool{name: "mcp__engram__mem_search_f4b70632"}
	memContext := &namedRecordingTool{name: "mcp__engram__mem_context_ddc4f4c7"}
	category := modelruntime.ToolCategory{Name: "mcp:engram", Description: "Engram"}
	metadata := modelruntime.ToolMetadata{Category: category, PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true}
	registry, err := tool.NewRegistry(
		tool.ToolRegistration{Tool: search, Metadata: metadata, Aliases: []string{"mem_search", "mcp__engram__mem_search"}},
		tool.ToolRegistration{Tool: memContext, Metadata: metadata, Aliases: []string{"mem_context", "mcp__engram__mem_context"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{
		cacheCapabilities: model.PromptCacheCapabilities{Key: true, SessionAffinity: true, AppendOnlyTools: true},
		responses: []*model.Response{
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"mcp:engram\",\"tools\":[\"mem_search\"]}"}]}`),
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s2","name":"select_tool_category","arguments":"{\"category\":\"mcp:engram\",\"tools\":[\"not_a_tool\"]}"}]}`),
			subagentTextResponse("done"),
		},
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "openai", Protocol: "responses", Model: "gpt-test",
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "alias-tools", nil, model.NewResponseInputText("search memory"), TaskOptions{ExecutionID: "alias-tools"}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("run: status=%s error=%v", result.Status, err)
	}
	additions := func(request model.ModelRequest) [][]string {
		var names [][]string
		for _, item := range request.Input.Items {
			addition, ok := item.(model.InputAdditionalTools)
			if !ok {
				continue
			}
			names = append(names, toolNames(addition.Tools))
		}
		return names
	}
	if got := additions(requester.requests[1]); !reflect.DeepEqual(got, [][]string{{"mcp__engram__mem_search_f4b70632"}}) {
		t.Fatalf("alias selection declared %v, want only the search tool", got)
	}
	if got := additions(requester.requests[2]); len(got) != 1 {
		t.Fatalf("unknown tool names fell back to the whole category: %v", got)
	}
}

func TestCategorySelectionRevealsOnlyRequestedTools(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	list := &namedRecordingTool{name: "inspect"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(list, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{
		cacheCapabilities: model.PromptCacheCapabilities{Key: true, SessionAffinity: true, AppendOnlyTools: true},
		responses: []*model.Response{
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"files\",\"tools\":[\"read_file\"]}"}]}`),
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s2","name":"select_tool_category","arguments":"{\"category\":\"files\",\"tools\":[\"inspect\"]}"}]}`),
			subagentTextResponse("done"),
		},
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "openai", Protocol: "responses", Model: "gpt-test",
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "partial-tools", nil, model.NewResponseInputText("list a dir"), TaskOptions{ExecutionID: "partial-tools"}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("run: status=%s error=%v", result.Status, err)
	}
	if len(requester.requests) != 3 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	additions := func(request model.ModelRequest) [][]string {
		var names [][]string
		for _, item := range request.Input.Items {
			addition, ok := item.(model.InputAdditionalTools)
			if !ok {
				continue
			}
			names = append(names, toolNames(addition.Tools))
		}
		return names
	}
	if got := additions(requester.requests[1]); !reflect.DeepEqual(got, [][]string{{"read_file"}}) {
		t.Fatalf("first selection declared %v, want only read_file", got)
	}
	if got := additions(requester.requests[2]); !reflect.DeepEqual(got, [][]string{{"read_file"}, {"inspect"}}) {
		t.Fatalf("second selection declared %v, want one addition per requested tool", got)
	}
	for index, request := range requester.requests {
		if request.ToolChoice == nil || request.ToolChoice.Mode == nil || *request.ToolChoice.Mode != "auto" {
			t.Fatalf("request %d did not keep automatic tool choice", index+1)
		}
	}
}

func TestAppendOnlyToolChoiceRestrictsPreviouslyAddedTools(t *testing.T) {
	addition := model.InputAdditionalTools{Role: model.RoleDeveloper, Tools: []model.ResponseTool{
		model.FunctionTool{Name: "old_write", Parameters: json.RawMessage(`{"type":"object"}`)},
	}}
	raw, err := json.Marshal(addition)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []model.InputItem{addition, &addition, model.UnknownInputItem{Raw: raw}} {
		input := model.NewResponseInputItems(item)
		choice := appendOnlyToolChoice(input, []string{"read_file"})
		if choice.Allowed == nil || len(choice.Allowed.Tools) != 1 || choice.Allowed.Tools[0].Name != "read_file" {
			t.Fatalf("old tool was not restricted: %+v", choice)
		}
		if choice := appendOnlyToolChoice(input, nil); choice.Mode == nil || *choice.Mode != "none" {
			t.Fatalf("old tool remains enabled with no visible tools: %+v", choice)
		}
	}
}

func TestCompactionRestoresAppendOnlyToolAdditions(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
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
		RunID:              "compact-tools",
		AgentID:            "lead",
		SelectedCategories: []string{"files"},
		AppendOnlyTools:    true,
		PermissionOverride: string(tool.PermissionModeFullAccess),
		ContextState: ContextState{History: model.ResponseInput{Items: []model.InputItem{
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("read")},
		}}},
	}
	request := model.ModelRequest{Input: &state.History}
	compacted, updated, changed, err := agent.applyCompactionResult(context.Background(), state, request, "threshold", CompactionResult{Backend: "local",
		Compacted: true, Items: state.History.Items,
	})
	if err != nil || !changed {
		t.Fatalf("compaction changed=%v error=%v", changed, err)
	}
	if len(updated.Input.Items) != 2 {
		t.Fatalf("compacted request items = %#v", updated.Input.Items)
	}
	additional, ok := compacted.History.Items[0].(model.InputAdditionalTools)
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

func TestCategorySubsetAppliesWithoutAppendOnlyTools(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	list := &namedRecordingTool{name: "inspect"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(list, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	// No cache capabilities: this is the plain top-level tool list path used by
	// providers such as DeepSeek.
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"files\",\"tools\":[\"read_file\"]}"}]}`),
		subagentTextResponse("done"),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "deepseek", Protocol: "responses", Model: "deepseek-flash",
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "subset-top-level", nil, model.NewResponseInputText("read a file"), TaskOptions{ExecutionID: "subset-top-level"}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("run: status=%s error=%v", result.Status, err)
	}
	if len(requester.requests) < 2 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	names := toolNames(requester.requests[1].Tools)
	for _, name := range names {
		if name == "inspect" {
			t.Fatalf("unrequested tool was declared: %v", names)
		}
	}
	found := false
	for _, name := range names {
		if name == "read_file" {
			found = true
		}
	}
	if !found {
		t.Fatalf("requested tool missing from top-level tools: %v", names)
	}
}

func TestRestoredMissingToolSubsetDoesNotExpandCategory(t *testing.T) {
	registry, err := tool.NewRegistry(toolRegistration(&namedRecordingTool{name: "inspect"},
		modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	for _, appendOnly := range []bool{false, true} {
		for _, names := range [][]string{nil, {"removed"}} {
			requester := &scriptedRequester{responses: []*model.Response{subagentTextResponse("done")},
				cacheCapabilities: model.PromptCacheCapabilities{AppendOnlyTools: appendOnly}}
			a, err := NewWithOptions(requester, registry, AgentOptions{Provider: "test", Model: "model"})
			if err != nil {
				t.Fatal(err)
			}
			previous := State{SelectedCategories: []string{"files"}, SelectedTools: map[string][]string{"files": names}}
			result, err := a.startTestTurn(t.Context(), "session", nil, model.NewResponseInputText("next"),
				TaskOptions{ExecutionID: "second", Conversation: previous.ConversationState()}, newTestStore(), Options{})
			if err != nil || result.Final == nil {
				t.Fatalf("restored task: %v", err)
			}
			request := requester.requests[0]
			if contains(toolNames(request.Tools), "inspect") {
				t.Fatal("restored subset expanded to the entire category")
			}
			for _, item := range request.Input.Items {
				if _, ok := item.(model.InputAdditionalTools); ok {
					t.Fatal("unexpected added tools")
				}
			}
			if _, ok := result.Final.ConversationState().SelectedTools["files"]; !ok {
				t.Fatal("lost category restriction")
			}
		}
	}
}

func TestToolSubsetSurvivesNextTask(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	list := &namedRecordingTool{name: "inspect"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(list, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registry.SetPermissionMode(tool.PermissionModeFullAccess)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"files\",\"tools\":[\"read_file\"]}"}]}`),
		subagentTextResponse("done"),
		subagentTextResponse("next"),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "deepseek", Protocol: "responses", Model: "deepseek-flash",
		CurrentPermissionMode: func() string { return string(tool.PermissionModeFullAccess) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(context.Background(), "session", nil, model.NewResponseInputText("first"), TaskOptions{ExecutionID: "first"}, store, Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("first: %v", err)
	}
	first := *result.Final
	if len(first.SelectedTools["files"]) == 0 {
		t.Fatalf("subset was not recorded in the conversation state: %+v", first.ConversationState())
	}
	if err := store.Delete(context.Background(), "session"); err != nil {
		t.Fatal(err)
	}
	result, err = agent.StartWithTranscript(context.Background(), "session", &first.History, &first.Transcript, model.NewResponseInputText("second"), TaskOptions{ExecutionID: "second", Conversation: first.ConversationState()}, store, Options{})
	if err != nil || result.Final == nil {
		t.Fatalf("second: %v", err)
	}
	if len(requester.requests) < 3 {
		t.Fatalf("requests=%d", len(requester.requests))
	}
	names := toolNames(requester.requests[2].Tools)
	for _, name := range names {
		if name == "inspect" {
			t.Fatalf("second task expanded the whole category: %v", names)
		}
	}
	found := false
	for _, name := range names {
		if name == "read_file" {
			found = true
		}
	}
	if !found {
		t.Fatalf("second task lost the selected tool: %v", names)
	}
}

func TestPermissionAndPlanSwitchKeepsHistoricalPrefixAndRestrictsToolChoice(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	write := &namedRecordingTool{name: "write_file"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(write, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceWrite, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{
		cacheCapabilities: model.PromptCacheCapabilities{Key: true, SessionAffinity: true, AppendOnlyTools: true},
		responses: []*model.Response{
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
			subagentTextResponse("task 1 done"),
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"stale_write","name":"write_file","arguments":"{}"}]}`),
			subagentTextResponse("task 2 done"),
			subagentTextResponse("task 3 done"),
		},
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "openai", Protocol: "responses", Model: "gpt-test",
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()

	// Task 1: full-access discovers files (read_file + write_file).
	res1, err := agent.startTestTurn(context.Background(), "s1", nil, model.NewResponseInputText("discover"), TaskOptions{ExecutionID: "e1"}, store, Options{})
	if err != nil || res1.Final == nil {
		t.Fatalf("task 1: %v", err)
	}
	first := *res1.Final
	_ = store.Delete(context.Background(), "s1")

	// Task 2: tighten permission mode to read-only. Historical InputAdditionalTools prefix stays intact,
	// ToolChoice restricts callable tools to read_file only, and calling write_file is rejected.
	if err := registry.SetPermissionMode(tool.PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	res2, err := agent.StartWithTranscript(context.Background(), "s1", &first.History, &first.Transcript, model.NewResponseInputText("plan"), TaskOptions{
		ExecutionID: "e2", Conversation: first.ConversationState(),
	}, store, Options{})
	if err != nil || res2.Final == nil {
		t.Fatalf("task 2: %v", err)
	}
	if write.calls != 0 {
		t.Fatalf("historically declared write_file ran %d times under read-only permission", write.calls)
	}
	req2 := requester.requests[2]
	if req2.ToolChoice == nil || req2.ToolChoice.Allowed == nil {
		t.Fatalf("expected Allowed tool_choice when historical additions contain forbidden tool, got %+v", req2.ToolChoice)
	}
	var allowedNames []string
	for _, entry := range req2.ToolChoice.Allowed.Tools {
		allowedNames = append(allowedNames, entry.Name)
	}
	if !contains(allowedNames, "read_file") || contains(allowedNames, "write_file") {
		t.Fatalf("read-only ToolChoice.Allowed = %v, want read_file only", allowedNames)
	}
	// Historical InputAdditionalTools item from Task 1 must still be present in Task 2 request.
	addCount2 := 0
	for _, item := range req2.Input.Items {
		if _, ok := item.(model.InputAdditionalTools); ok {
			addCount2++
		}
	}
	if addCount2 != 1 {
		t.Fatalf("task 2 additional_tools count = %d, want 1 (preserved prefix)", addCount2)
	}

	// Task 3: restore full-access; write_file must not be re-declared in InputAdditionalTools.
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	second := *res2.Final
	_ = store.Delete(context.Background(), "s1")
	res3, err := agent.StartWithTranscript(context.Background(), "s1", &second.History, &second.Transcript, model.NewResponseInputText("implement"), TaskOptions{
		ExecutionID: "e3", Conversation: second.ConversationState(),
	}, store, Options{})
	if err != nil || res3.Final == nil {
		t.Fatalf("task 3: %v", err)
	}
	req3 := requester.requests[4]
	addCount3 := 0
	for _, item := range req3.Input.Items {
		if _, ok := item.(model.InputAdditionalTools); ok {
			addCount3++
		}
	}
	if addCount3 != 1 {
		t.Fatalf("task 3 re-declared historical tools: additional_tools count = %d, want 1", addCount3)
	}
}

func TestExtensionTurnSwitchPreservesToolCatalogAndCachePrefix(t *testing.T) {
	read := &namedRecordingTool{name: "read_file"}
	write := &namedRecordingTool{name: "write_file"}
	registry, err := tool.NewRegistry(
		toolRegistration(read, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true),
		toolRegistration(write, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceWrite, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{
		cacheCapabilities: model.PromptCacheCapabilities{Key: true, SessionAffinity: true, AppendOnlyTools: true},
		responses: []*model.Response{
			mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"s1","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`),
			subagentTextResponse("normal done"),
			subagentTextResponse("plan done"),
			subagentTextResponse("implement done"),
		},
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		Provider: "openai", Protocol: "responses", Model: "gpt-test",
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()

	res1, err := agent.startTestTurn(context.Background(), "plan-cache", nil, model.NewResponseInputText("discover"), TaskOptions{ExecutionID: "e1"}, store, Options{})
	if err != nil || res1.Final == nil {
		t.Fatalf("task 1: %v", err)
	}
	_ = store.Delete(context.Background(), "plan-cache")
	res2, err := agent.StartWithTranscript(context.Background(), "plan-cache", &res1.Final.History, &res1.Final.Transcript, model.NewResponseInputText("plan"), TaskOptions{
		ExecutionID: "e2", Extensions: map[string]json.RawMessage{"test.workflow": json.RawMessage(`{"active":true}`)}, Conversation: res1.Final.ConversationState(),
	}, store, Options{})
	if err != nil || res2.Final == nil {
		t.Fatalf("task 2: %v", err)
	}
	_ = store.Delete(context.Background(), "plan-cache")
	res3, err := agent.StartWithTranscript(context.Background(), "plan-cache", &res2.Final.History, &res2.Final.Transcript, model.NewResponseInputText("implement"), TaskOptions{
		ExecutionID: "e3", Conversation: res2.Final.ConversationState(),
	}, store, Options{})
	if err != nil || res3.Final == nil {
		t.Fatalf("task 3: %v", err)
	}
	if (requester.requests[2].ToolChoice != nil && requester.requests[2].ToolChoice.Allowed != nil) ||
		(requester.requests[3].ToolChoice != nil && requester.requests[3].ToolChoice.Allowed != nil) ||
		!reflect.DeepEqual(requester.requests[1].ToolChoice, requester.requests[2].ToolChoice) ||
		!reflect.DeepEqual(requester.requests[2].ToolChoice, requester.requests[3].ToolChoice) {
		t.Fatalf("Extension turn switch unexpectedly narrowed ToolChoice: initial=%+v switch=%+v final=%+v", requester.requests[1].ToolChoice, requester.requests[2].ToolChoice, requester.requests[3].ToolChoice)
	}
	if !reflect.DeepEqual(requester.requests[1].Tools, requester.requests[2].Tools) || !reflect.DeepEqual(requester.requests[2].Tools, requester.requests[3].Tools) {
		t.Fatal("extension turn switch mutated top-level tool catalog")
	}
}

func TestParallelMediaChargesOneRoundBudget(t *testing.T) {
	agent, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{AttachmentLimits: modelruntime.AttachmentLimits{MaxTotalBytes: 1}})
	if err != nil {
		t.Fatal(err)
	}
	state := State{
		Batch: lune.Batch[model.OutputFunctionCall]{PendingCalls: []model.OutputFunctionCall{{CallID: "a", Name: "read_file"}, {CallID: "b", Name: "read_file"}}},
	}
	state = agent.appendToolOutput(state, model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputParts(model.InputAudio{Data: "YQ==", Format: "mp3"})})
	state = agent.appendToolOutput(state, model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputParts(model.InputVideo{Data: "Yg==", Format: "mp4"})})
	got := state.History.Items[1].(model.InputFunctionCallOutput).Output
	if got.Text == nil || !strings.Contains(*got.Text, "maxTotalBytes") || len(got.Parts) > 0 {
		t.Fatalf("over budget: %+v", got)
	}
}

func TestCacheTraceReportsBindingAndReasoningChanges(t *testing.T) {
	s := State{Provider: "p", ModelContextKey: "a"}
	r := model.ModelRequest{Model: "m", Input: model.NewResponseInputText("stable")}
	s.LastRequest, _ = traceRequest(s, r, "previous", "read-only")
	s.ModelContextKey = "b"
	r.Reasoning = &model.ReasoningConfig{Effort: "high"}
	got, _ := traceRequest(s, r, "next", "read-only")
	if !reflect.DeepEqual(got.Changes, []string{"binding_changed", "reasoning_changed"}) {
		t.Fatal(got.Changes)
	}
}

type measuringRequester struct {
	scriptedRequester
	estimates []int64
}

func (r *measuringRequester) CreateResponse(ctx context.Context, request model.ResponseRequest) (*model.Response, error) {
	r.estimates = append(r.estimates, modelruntime.EstimateInputTokens(request))
	return r.scriptedRequester.CreateResponse(ctx, request)
}

// Calibrate within this task only. Replaying with identical usage must not
// change the request bytes or require an extra call to the provider.
func TestMeasuredOutputCap(t *testing.T) {
	run := func() []byte {
		registry, err := tool.NewRegistry(toolRegistration(&namedRecordingTool{name: "read_file"}, modelruntime.ToolCategory{Name: "files", Description: "Files"}, publictool.PermissionWorkspaceRead, true))
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		first := mustDecodeResponse(t, `{"output":[{"type":"function_call","call_id":"a","name":"select_tool_category","arguments":"{\"category\":\"files\"}"}]}`)
		first.Usage.InputTokens = 5000
		req := &measuringRequester{}
		req.responses = []*model.Response{first, subagentTextResponse("done")}
		a, err := NewWithOptions(req, registry, AgentOptions{Provider: "test", Model: "test"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := a.startTestTurn(t.Context(), "session", nil, model.NewResponseInputText("first"), TaskOptions{ExecutionID: "first", ContextWindow: 8192, MaxOutputTokens: 6000}, newTestStore(), Options{})
		if err != nil || result.Final == nil || len(req.requests) != 2 {
			t.Fatal(err, len(req.requests))
		}
		start, next := req.requests[0], req.requests[1]
		want := 8192 - first.Usage.InputTokens - (req.estimates[1] - req.estimates[0])
		if start.MaxOutputTokens != nil || next.MaxOutputTokens == nil || *next.MaxOutputTokens != want {
			t.Fatalf("unexpected output caps, want default then %d, requests %v", want, req.estimates)
		}
		b, err := json.Marshal(req.requests)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if !reflect.DeepEqual(run(), run()) {
		t.Fatal("request bytes changed across replay")
	}
}

func TestMeasuredInputFollowsOnlyMatchingHistory(t *testing.T) {
	r := model.ModelRequest{Model: "demo", Input: model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("one")})}
	s := State{Provider: "p", Protocol: "responses", ModelContextKey: "a"}
	s.LastRequest, _ = traceRequest(s, r, "1", "workspace")
	for _, test := range []struct {
		name  string
		match bool
	}{
		{"append", true}, {"discover", true}, {"model", false}, {"profile-binding", false}, {"rewrite", false}, {"shorten", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, req := s, r
			req.Input = model.NewResponseInputItems(r.Input.Items...)
			switch test.name {
			case "append":
				req.Input.Items = append(req.Input.Items, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("more")})
			case "discover":
				req.Tools = []model.ResponseTool{model.FunctionTool{Name: "new"}}
			case "model":
				req.Model = "another"
			case "profile-binding":
				next.ModelContextKey = "b"
			case "rewrite":
				req.Input.Items[0] = model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("changed")}
			case "shorten":
				req.Input.Items = nil
			}
			if _, ok := traceRequest(next, req, "2", "workspace"); ok != test.match {
				t.Fatal("wrong pressure reuse", ok)
			}
		})
	}
}

func TestBudgetUsesMeasuredPrefixAndRawSuffix(t *testing.T) {
	state := State{Provider: "p", Protocol: "responses", ModelContextKey: "same"}
	state.Execution.TokenBudget = 100000
	r := model.ModelRequest{Model: "model", Input: model.NewResponseInputItems(model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("small estimate")})}
	state.LastRequest, _ = traceRequest(state, r, "first", "workspace")
	state.LastRequest.InputTokens = 11287
	r.Input.Items = append(r.Input.Items, model.UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","name":"read_file","call_id":"x","arguments":"{}"}`)},
		model.InputFunctionCallOutput{CallID: "x", Output: model.NewToolOutputText("result")})
	trace, ok := traceRequest(state, r, "next", "workspace")
	if !ok || trace.ReservationFloor < 11287+int64(len("read_file{}result")) {
		t.Fatal("ignored measured input or replayed call")
	}
	state.LastRequest.InputOverhead = 11000
	r.Tools = []model.ResponseTool{model.FunctionTool{Name: "new", Description: strings.Repeat("introduced ", 800)}}
	withTools, ok := traceRequest(state, r, "discover", "workspace")
	if !ok || withTools.ReservationFloor < trace.ReservationFloor || withTools.ReservationFloor < modelruntime.EstimateInputTokens(r)+state.LastRequest.InputOverhead {
		t.Fatal("discovery lost a measured reservation floor")
	}
	state.LastRequest.Compacted = true
	if trace, ok = traceRequest(state, r, "rebuilt", "workspace"); ok || trace.ReservationFloor != 0 {
		t.Fatal("retained pre-compaction charge")
	}
	state.LastRequest.Compacted = false
	state.ModelContextKey = "changed"
	if trace, ok = traceRequest(state, r, "next", "workspace"); ok || trace.ReservationFloor != 0 {
		t.Fatal("stale budget pressure")
	}
}

func TestSelectionKeepsWholeCategoryAndBoundsFeedback(t *testing.T) {
	cat := modelruntime.ToolCategory{Name: "files", Description: "Files"}
	read := toolRegistration(&namedRecordingTool{name: "read_file"}, cat, publictool.PermissionWorkspaceRead, true)
	read.Aliases = []string{"read"}
	list := toolRegistration(&namedRecordingTool{name: "inspect"}, cat, publictool.PermissionWorkspaceRead, true)
	for _, appendOnly := range []bool{false, true} {
		r, err := tool.NewRegistry(read, list)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		req := &scriptedRequester{cacheCapabilities: model.PromptCacheCapabilities{AppendOnlyTools: appendOnly}}
		for i, subset := range [][]string{nil, {"read_file", "read"}, {strings.Repeat("x", publictool.OutputMaxBytes*2)}} {
			args, _ := json.Marshal(map[string]any{"category": "files", "tools": subset})
			data, _ := json.Marshal(map[string]any{"output": []any{map[string]any{"type": "function_call", "call_id": string(rune('a' + i)), "name": modelruntime.CategorySelectorName, "arguments": string(args)}}})
			req.responses = append(req.responses, mustDecodeResponse(t, string(data)))
		}
		req.responses = append(req.responses, subagentTextResponse("done"))
		a, err := NewWithOptions(req, r, AgentOptions{Provider: "test", Model: "model"})
		if err != nil {
			t.Fatal(err)
		}
		result, err := a.startTestTurn(t.Context(), "s", nil, model.NewResponseInputText("go"), TaskOptions{ExecutionID: "e"}, newTestStore(), Options{})
		if err != nil || result.Final == nil {
			t.Fatal(err)
		}
		if _, narrowed := result.Final.SelectedTools["files"]; narrowed {
			t.Error("full category narrowed by a later selection")
		}
		if len(req.requests) != 4 {
			t.Fatal("unexpected model request count")
		}
		last := req.requests[3]
		names := toolNames(last.Tools)
		for _, item := range last.Input.Items {
			if added, ok := replayedToolAddition(item); ok && added != nil {
				names = append(names, toolNames(added.Tools)...)
			}
		}
		for _, name := range []string{"read_file", "inspect"} {
			count := 0
			for _, n := range names {
				if n == name {
					count++
				}
			}
			if count != 1 {
				t.Errorf("expected a single declaration for %s, got %v", name, names)
			}
		}
		var checked int
		for _, item := range result.Final.History.Items {
			out, ok := item.(model.InputFunctionCallOutput)
			if !ok || out.Output.Text == nil {
				continue
			}
			if out.CallID == "b" {
				checked++
				if strings.Count(*out.Output.Text, "read_file") != 1 {
					t.Error("duplicate canonical name")
				}
			}
			if out.CallID == "c" {
				checked++
				if len(*out.Output.Text) > publictool.OutputMaxBytes {
					t.Error("selector bypassed output budget")
				}
			}
		}
		if checked != 2 {
			t.Fatal("missing selection replies")
		}
	}
}
