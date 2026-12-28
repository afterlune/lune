package core

import (
	"context"
	"encoding/json"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestCoreRoutesCommandsThroughInjectedExecutor(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("select-command", "select_tool_category", `{"category":"command"}`),
		hostToolCallResponse("command-call", "command", `{"command":"echo safe"}`),
		hostTextResponse("finished"),
	}}
	var received publictool.CommandRequest
	workspace := canonicalTestDir(t)
	executor := hostCommandExecutorFunc(func(ctx context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		received = request
		if got := publictool.InvocationID(ctx); got != request.InvocationID {
			t.Errorf("command context invocation ID=%q, request=%q", got, request.InvocationID)
		}
		return publictool.CommandResult{Output: "safe output", ExitCode: new(0)}, nil
	})
	client, err := newTestCore(Config{
		Workspace: workspace, StateDir: t.TempDir(),
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders:  map[string]publicmodel.Provider{"host": provider},
		CommandExecutor: executor,
		Tools: []publictool.Registration{{
			Tool: &testCommandDelegateTool{workspace: workspace, executor: executor},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "command", Description: "Run shell commands."},
				PermissionClass: publictool.PermissionCommand,
			},
		}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		if err := client.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if err := client.SetPermissionMode(PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, _ := NewTaskInput("run the safe command")
	if _, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: input}); err != nil {
		t.Fatalf("RunTask: %v", err)
	}
	if received.Command != "echo safe" || received.Workspace != client.Workspace() || received.InvocationID == "" {
		t.Fatalf("command request = %#v", received)
	}
}

type hostCommandExecutorFunc func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error)

func (f hostCommandExecutorFunc) Execute(ctx context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
	return f(ctx, request)
}

type testCommandDelegateTool struct {
	workspace string
	executor  publictool.CommandExecutor
}

func (t *testCommandDelegateTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        "command",
		Description: "Run a command via the injected CommandExecutor.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
	}
}

func (t *testCommandDelegateTool) Run(ctx context.Context, raw json.RawMessage) publictool.Result {
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return publictool.Result{Err: err}
	}
	res, err := t.executor.Execute(ctx, publictool.CommandRequest{
		Command:      args.Command,
		Workspace:    t.workspace,
		InvocationID: publictool.InvocationID(ctx),
	})
	if err != nil {
		return publictool.Result{Output: res.Output, Err: err}
	}
	return publictool.Result{Output: res.Output}
}
