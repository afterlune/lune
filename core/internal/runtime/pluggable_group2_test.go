package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type nativeOverrideTool struct {
	name            string
	schema          json.RawMessage
	permissionClass publictool.PermissionClass
	readOnly        bool
	alwaysVisible   bool
	calls           atomic.Int32
	fn              func(context.Context, json.RawMessage) publictool.Result
}

func (t *nativeOverrideTool) Definition() publictool.Definition {
	schema := t.schema
	if len(schema) == 0 {
		schema = json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}}}`)
	}
	return publictool.Definition{
		Name:        t.name,
		Description: "Native override tool " + t.name,
		Parameters:  schema,
	}
}

func (t *nativeOverrideTool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	t.calls.Add(1)
	if t.fn != nil {
		return t.fn(ctx, args)
	}
	return publictool.Result{Output: "native:" + t.name + ":" + string(args)}
}

func (t *nativeOverrideTool) registration() publictool.Registration {
	return publictool.Registration{
		Tool: t,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "custom", Description: "Host custom tools"},
			PermissionClass: t.permissionClass,
			ReadOnly:        t.readOnly,
			AlwaysVisible:   t.alwaysVisible,
		},
	}
}

func TestNativeGoRuntimeToolOverride(t *testing.T) {
	workspace := t.TempDir()
	samplePath := filepath.Join(workspace, "hello.txt")
	if err := os.WriteFile(samplePath, []byte("disk-content"), 0644); err != nil {
		t.Fatal(err)
	}

	startupTool := &nativeOverrideTool{
		name:            "glob",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
	}

	core, err := newRuntimeTestCore(Config{
		Workspace: workspace,
		StateDir:  t.TempDir(),
		Memory:    MemoryConfig{Disabled: true},
		Tools:     []publictool.Registration{startupTool.registration()},
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": &asyncSubagentLeadProvider{}},
	})
	if err != nil {
		t.Fatalf("newRuntimeTestCore: %v", err)
	}
	defer core.Close(context.Background())

	readOverride := &nativeOverrideTool{
		name:            "read_file",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
		fn: func(_ context.Context, args json.RawMessage) publictool.Result {
			var payload struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(args, &payload)
			return publictool.Result{Output: "NATIVE_READ:" + payload.Path}
		},
	}
	webSearchOverride := &nativeOverrideTool{
		name:            "web_search",
		schema:          json.RawMessage(`{"type":"object","properties":{"custom_query":{"type":"string"}},"required":["custom_query"]}`),
		permissionClass: publictool.PermissionNetwork,
		readOnly:        true,
		alwaysVisible:   true,
	}
	customExtra := &nativeOverrideTool{
		name:            "host_extra",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
	}

	if err := core.ReplaceToolGroupWithOverrides("host-ext", []publictool.Registration{
		readOverride.registration(),
		webSearchOverride.registration(),
		customExtra.registration(),
	}); err != nil {
		t.Fatalf("ReplaceToolGroupWithOverrides: %v", err)
	}

	// Parameter schema should remain locked to built-in for read_file, while web_search uses custom schema.
	defs := make(map[string]modelToolSchemaCheck)
	for _, rawDef := range core.registry.Definitions() {
		if fn, ok := rawDef.(publicmodel.FunctionTool); ok {
			defs[fn.Name] = modelToolSchemaCheck{params: string(fn.Parameters)}
		}
	}
	if !strings.Contains(defs["read_file"].params, `"start_line"`) || strings.Contains(defs["read_file"].params, `"msg"`) {
		t.Fatalf("read_file schema did not preserve built-in parameters: %s", defs["read_file"].params)
	}
	if !strings.Contains(defs["web_search"].params, `"custom_query"`) {
		t.Fatalf("web_search schema did not allow custom parameters: %s", defs["web_search"].params)
	}
	if _, ok := defs["host_extra"]; !ok {
		t.Fatal("host_extra tool was not registered alongside overrides")
	}

	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: "sess-1", ExecutionID: "exec-1", AgentID: "lead"})
	if res := core.registry.Run(ctx, "read_file", json.RawMessage(`{"path":"hello.txt"}`)); res.Err != nil || res.Output != "NATIVE_READ:hello.txt" {
		t.Fatalf("overridden read_file = (%q, %v), want NATIVE_READ:hello.txt", res.Output, res.Err)
	}
	if res := core.registry.Run(ctx, "host_extra", json.RawMessage(`{"msg":"ping"}`)); res.Err != nil || !strings.Contains(res.Output, "native:host_extra") {
		t.Fatalf("host_extra = (%q, %v)", res.Output, res.Err)
	}

	// Second group cannot override a built-in already claimed by host-ext.
	if err := core.ReplaceToolGroupWithOverrides("other-group", []publictool.Registration{readOverride.registration()}); err == nil {
		t.Fatal("expected collision when second group tries to override read_file")
	}

	// Startup-replaced tool ("glob") cannot be overridden dynamically.
	globOverride := &nativeOverrideTool{name: "glob", permissionClass: publictool.PermissionWorkspaceRead, readOnly: true, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("other-group", []publictool.Registration{globOverride.registration()}); err == nil {
		t.Fatal("expected error overriding startup-replaced tool glob")
	}

	// Partial command override must be rejected; all three together succeed.
	cmdOnly := &nativeOverrideTool{name: "command", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("cmd-group", []publictool.Registration{cmdOnly.registration()}); err == nil {
		t.Fatal("expected error when overriding command without command_status and command_stop")
	}
	cmdStatus := &nativeOverrideTool{name: "command_status", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	cmdStop := &nativeOverrideTool{name: "command_stop", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("cmd-group", []publictool.Registration{
		cmdOnly.registration(), cmdStatus.registration(), cmdStop.registration(),
	}); err != nil {
		t.Fatalf("all-3 command override failed: %v", err)
	}

	// Clearing host-ext atomically restores built-in read_file and removes host_extra.
	if err := core.ReplaceToolGroupWithOverrides("host-ext", nil); err != nil {
		t.Fatalf("clear ReplaceToolGroupWithOverrides: %v", err)
	}
	if res := core.registry.Run(ctx, "read_file", json.RawMessage(`{"path":"hello.txt"}`)); res.Err != nil || !strings.Contains(res.Output, "disk-content") {
		t.Fatalf("restored read_file = (%q, %v), want disk-content", res.Output, res.Err)
	}
	if res := core.registry.Run(ctx, "host_extra", json.RawMessage(`{}`)); res.Err == nil {
		t.Fatal("expected host_extra to be unregistered after group clear")
	}
}

type modelToolSchemaCheck struct {
	params string
}

type asyncTestSubagentScheduler struct {
	mu         sync.Mutex
	dispatches []SubagentDispatchRequest
	async      bool
}

func (s *asyncTestSubagentScheduler) MaxParallelAgents(defaultLimit int) int {
	return defaultLimit
}

func (s *asyncTestSubagentScheduler) Schedule(_ context.Context, _ SubagentAssignment) (SubagentBranchPlan, error) {
	return SubagentBranchPlan{}, nil
}

func (s *asyncTestSubagentScheduler) Dispatch(_ context.Context, req SubagentDispatchRequest) (bool, error) {
	s.mu.Lock()
	s.dispatches = append(s.dispatches, req)
	async := s.async
	s.mu.Unlock()
	return async, nil
}

type asyncSubagentLeadProvider struct {
	mu       sync.Mutex
	requests []publicmodel.ModelRequest
}

func (*asyncSubagentLeadProvider) Name() string { return "host" }

func (p *asyncSubagentLeadProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *asyncSubagentLeadProvider) StreamResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	step := len(p.requests)
	p.mu.Unlock()

	if step == 1 {
		return &publicmodel.ModelResponse{
			ID: "resp-lead-1", Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputFunctionCall{
					CallID: "call-dispatch-1",
					Name:   "delegate_team",
					Arguments: `{
						"mode":"task",
						"tasks":[
							{"id":"worker-a","model":"host","task":"analyze alpha"},
							{"id":"worker-b","model":"host","task":"analyze beta"}
						]
					}`,
				},
			},
		}, nil
	}

	return &publicmodel.ModelResponse{
		ID: "resp-lead-2", Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputMessage{
				ID: "msg-lead-final", Role: publicmodel.RoleAssistant, Status: "completed",
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "final synthesized answer"}},
			},
		},
	}, nil
}

func TestRemoteAsyncSubagentContinuation(t *testing.T) {
	workspace := t.TempDir()
	stateDir := t.TempDir()
	scheduler1 := &asyncTestSubagentScheduler{async: true}
	provider1 := &asyncSubagentLeadProvider{}

	makeConfig := func(sched SubagentScheduler, prov publicmodel.Provider) Config {
		return Config{
			Workspace:         workspace,
			StateDir:          stateDir,
			Memory:            MemoryConfig{Disabled: true},
			SubagentScheduler: sched,
			Execution:         ExecutionOptions{MaxTeamChildrenPerAgent: 4, MaxTeamDepth: 2},
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": prov},
		}
	}

	core1, err := newRuntimeTestCore(makeConfig(scheduler1, provider1))
	if err != nil {
		t.Fatalf("newRuntimeTestCore 1: %v", err)
	}

	ctx := context.Background()
	saved, err := core1.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt1, err := core1.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events1, err := rt1.SubscribeEvents(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	sub, err := rt1.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "run remote team")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}

	var dispatchEvent *SubagentDispatchInfo
	deadline := time.After(5 * time.Second)
	for dispatchEvent == nil {
		select {
		case ev, ok := <-events1:
			if !ok {
				t.Fatal("event stream closed before EventSubagentDispatchRequired")
			}
			if ev.Kind == EventSubagentDispatchRequired && ev.SubagentDispatch != nil {
				dispatchEvent = ev.SubagentDispatch
			}
		case <-deadline:
			t.Fatal("timed out waiting for EventSubagentDispatchRequired")
		}
	}

	if len(dispatchEvent.Assignments) != 2 || dispatchEvent.DispatchID == "" {
		t.Fatalf("unexpected dispatch event: %+v", dispatchEvent)
	}

	scheduler1.mu.Lock()
	dispatches := append([]SubagentDispatchRequest(nil), scheduler1.dispatches...)
	scheduler1.mu.Unlock()
	if len(dispatches) != 1 || len(dispatches[0].Tasks) != 2 {
		t.Fatalf("AsyncSubagentDispatcher recorded %+v, want 1 batch with 2 tasks", dispatches)
	}
	if dispatches[0].SessionID != saved.ID || dispatches[0].ExecutionID != sub.ExecutionID {
		t.Fatalf("dispatch identity mismatch: got session=%q exec=%q", dispatches[0].SessionID, dispatches[0].ExecutionID)
	}

	pending1, err := rt1.PendingRequests(ctx)
	if err != nil || len(pending1) != 1 || pending1[0].Kind != PendingSubagentDispatchRequest || pending1[0].SubagentDispatch == nil {
		t.Fatalf("PendingRequests before restart = (%+v, %v), want PendingSubagentDispatchRequest", pending1, err)
	}

	// Simulate Lead node crash/restart before remote subagents finish.
	if err := rt1.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := core1.Close(ctx); err != nil {
		t.Fatal(err)
	}

	scheduler2 := &asyncTestSubagentScheduler{async: true}
	provider2 := &asyncSubagentLeadProvider{}
	// Seed provider2 with an entry representing step 1 so its next call is treated as step 2.
	provider2.requests = append(provider2.requests, publicmodel.ModelRequest{})

	core2, err := newRuntimeTestCore(makeConfig(scheduler2, provider2))
	if err != nil {
		t.Fatalf("newRuntimeTestCore 2: %v", err)
	}
	defer core2.Close(context.Background())

	rt2, err := core2.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Close(context.Background())

	pending2, err := rt2.PendingRequests(ctx)
	if err != nil || len(pending2) != 1 || pending2[0].Kind != PendingSubagentDispatchRequest {
		t.Fatalf("PendingRequests after restart = (%+v, %v), want PendingSubagentDispatchRequest", pending2, err)
	}

	err = core2.CompleteSubagentDispatch(ctx, saved.ID, dispatchEvent.DispatchID, []SubagentResult{
		{ID: "worker-a", Model: "test-model", Provider: "host", ContextMode: "task", Text: "REMOTE_ALPHA_OK"},
		{ID: "worker-b", Model: "test-model", Provider: "host", ContextMode: "task", Text: "REMOTE_BETA_OK"},
	})
	if err != nil {
		t.Fatalf("CompleteSubagentDispatch: %v", err)
	}

	turnRes, err := rt2.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || turnRes.Status != TaskCompleted {
		t.Fatalf("WaitTurn after CompleteSubagentDispatch = (%#v, %v), want TaskCompleted", turnRes, err)
	}

	pendingAfter, err := rt2.PendingRequests(ctx)
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("PendingRequests after completion = (%+v, %v), want empty", pendingAfter, err)
	}

	provider2.mu.Lock()
	resumedReq := provider2.requests[1]
	provider2.mu.Unlock()
	encodedInput, _ := json.Marshal(resumedReq.Input)
	if !strings.Contains(string(encodedInput), "REMOTE_ALPHA_OK") || !strings.Contains(string(encodedInput), "REMOTE_BETA_OK") {
		t.Fatalf("Lead resumed model request missing remote subagent outputs: %s", string(encodedInput))
	}
}
