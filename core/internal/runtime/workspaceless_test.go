package runtime

import (
	"context"
	"encoding/json"
	"testing"

	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestBuiltInToolsNoneAndWebRunWithoutWorkspace(t *testing.T) {
	customTool := &countedHostTool{name: "host_echo", permissionClass: publictool.PermissionNetwork}
	customReg := customTool.registration()
	customReg.Metadata.AlwaysVisible = true

	t.Run("none", func(t *testing.T) {
		provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
			hostToolCallResponse("call-1", "host_echo", `{}`),
			hostTextResponse("done-none"),
		}}
		cfg := testProtocolConfig(Config{
			StateDir:       t.TempDir(),
			BuiltInTools:   BuiltInToolsNone,
			Memory:         MemoryConfig{Disabled: true},
			ModelConfig:    runtimeTestConfig("", "", provider).ModelConfig,
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
			Tools:          []publictool.Registration{customReg},
		})
		coreClient, err := New(cfg)
		if err != nil {
			t.Fatalf("New BuiltInToolsNone: %v", err)
		}
		t.Cleanup(func() { _ = coreClient.Close(context.Background()) })

		defs := coreClient.registry.Definitions()
		if len(defs) != 3 {
			t.Fatalf("registered tools = %#v, want [get_goal, host_echo, update_goal]", defs)
		}
		for _, banned := range []string{"read_file", "write_file", "edit_file", "command", "command_stop", "list_dir", "glob", "grep", "web_search", "web_fetch"} {
			if _, ok := coreClient.registry.ToolMetadata(banned); ok {
				t.Fatalf("unexpected tool %q registered under BuiltInToolsNone", banned)
			}
		}

		saved, err := coreClient.CreateSession(context.Background(), nil)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		rt, err := coreClient.OpenSessionRuntime(context.Background(), saved.ID)
		if err != nil {
			t.Fatalf("OpenSessionRuntime: %v", err)
		}
		sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
			Input:          TaskInput{Raw: json.RawMessage(`"hello"`)},
			PermissionMode: PermissionFullAccess,
		}, StartIfIdle)
		if err != nil {
			t.Fatalf("SubmitTurn: %v", err)
		}
		result, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
		if err != nil {
			t.Fatalf("WaitTurn: %v", err)
		}
		if result.Status != TaskCompleted || customTool.calls.Load() != 1 {
			t.Fatalf("result=%#v calls=%d", result, customTool.calls.Load())
		}
	})

	t.Run("web", func(t *testing.T) {
		cfg := testProtocolConfig(Config{
			StateDir:       t.TempDir(),
			BuiltInTools:   BuiltInToolsWeb,
			Memory:         MemoryConfig{Disabled: true},
			ModelConfig:    runtimeTestConfig("", "", &scriptedHostProvider{}).ModelConfig,
			ModelProviders: map[string]publicmodel.Provider{"host": &scriptedHostProvider{}},
		})
		coreClient, err := New(cfg)
		if err != nil {
			t.Fatalf("New BuiltInToolsWeb: %v", err)
		}
		t.Cleanup(func() { _ = coreClient.Close(context.Background()) })

		defs := coreClient.registry.Definitions()
		if len(defs) != 4 {
			t.Fatalf("registered web tools count = %d, want 4 (get_goal, update_goal, web_fetch, web_search): %#v", len(defs), defs)
		}
		for _, banned := range []string{"read_file", "write_file", "edit_file", "command", "command_stop", "list_dir", "glob", "grep"} {
			if _, ok := coreClient.registry.ToolMetadata(banned); ok {
				t.Fatalf("coding tool %q registered under BuiltInToolsWeb", banned)
			}
		}
	})
}

func TestWorkspacelessDisklessWithCustomStores(t *testing.T) {
	ss := newFencedSessionStore(t)
	gs := newSharedGraphStore(t)
	leases := newInMemoryLeaseGuard()
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostTextResponse("diskless-ok"),
	}}
	cfg := testProtocolConfig(Config{
		BuiltInTools:   BuiltInToolsNone,
		Memory:         MemoryConfig{Disabled: true},
		SessionStore:   ss,
		GraphStore:     gs,
		LeaseGuard:     leases,
		ModelConfig:    runtimeTestConfig("", "", provider).ModelConfig,
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
	})
	coreClient, err := New(cfg)
	if err != nil {
		t.Fatalf("New diskless Core: %v", err)
	}
	t.Cleanup(func() { _ = coreClient.Shutdown(context.Background()) })

	saved, err := coreClient.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rt, err := coreClient.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input: TaskInput{Raw: json.RawMessage(`"ping"`)},
	}, StartIfIdle)
	if err != nil {
		t.Fatalf("SubmitTurn: %v", err)
	}
	result, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil || result.Status != TaskCompleted {
		evts, _ := rt.RecentRuntimeEvents(context.Background(), 20)
		t.Fatalf("diskless WaitTurn = %#v, err=%v events=%#v", result, err, evts)
	}
}
