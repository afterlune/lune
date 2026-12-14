package tool

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	publictool "github.com/afterlune/lune/core/tool"
)

// Plan mode must ask the sandbox for a read-only workspace and no network, so
// the restriction is enforced by kernel policy instead of the tool name.
func TestPlanModeRequestsReadOnlySandbox(t *testing.T) {
	var captured publictool.SandboxPolicy
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		captured = request.Sandbox
		return publictool.CommandResult{Output: "ok"}, nil
	})
	tool := CommandTool{Workspace: t.TempDir(), Executor: executor}
	ctx := publictool.WithPlanReadOnlyShell(context.Background(), true)
	err := tool.Run(ctx, json.RawMessage(`{"command":"git status"}`)).Err
	if runtime.GOOS == "windows" {
		// AppContainer cannot mount the workspace read-only, so the executor
		// must refuse instead of running the command with write access.
		if err == nil || !strings.Contains(err.Error(), "read-only shell is not supported on Windows") {
			t.Fatalf("windows plan shell = %v, want an explicit refusal", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !captured.ReadOnlyWorkspace {
		t.Fatalf("plan shell did not request a read-only workspace: %+v", captured)
	}
	if captured.Network {
		t.Fatalf("plan shell kept network access: %+v", captured)
	}
}

// Outside Plan mode the sandbox policy must stay unchanged.
func TestNormalModeKeepsWritableSandbox(t *testing.T) {
	var captured publictool.SandboxPolicy
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		captured = request.Sandbox
		return publictool.CommandResult{Output: "ok"}, nil
	})
	tool := CommandTool{Workspace: t.TempDir(), Executor: executor}
	if err := tool.Run(context.Background(), json.RawMessage(`{"command":"git status"}`)).Err; err != nil {
		t.Fatalf("run: %v", err)
	}
	if captured.ReadOnlyWorkspace || !captured.Network {
		t.Fatalf("normal mode policy changed: %+v", captured)
	}
}

func TestReadOnlyShellRefusesFallbackToDirectExecution(t *testing.T) {
	dir := t.TempDir()

	// DirectCommandExecutor itself must reject ReadOnlyWorkspace rather than running writable on host.
	_, err := (DirectCommandExecutor{}).Execute(context.Background(), publictool.CommandRequest{
		Command:   "echo should-not-run",
		Workspace: dir,
		Sandbox:   publictool.SandboxPolicy{ReadOnlyWorkspace: true},
	})
	if err == nil || !strings.Contains(err.Error(), "requires an active OS sandbox") {
		t.Fatalf("DirectCommandExecutor ReadOnlyWorkspace = %v, want sandbox requirement error", err)
	}

	// CommandTool with AllowLocalCommand=true or LUNE_SANDBOX=off must also refuse read-only shell fallback.
	localTool := CommandTool{Workspace: dir, AllowLocalCommand: true}
	res := localTool.Run(publictool.WithPlanReadOnlyShell(context.Background(), true), json.RawMessage(`{"command":"echo should-not-run"}`))
	if res.Err == nil {
		t.Fatal("CommandTool with AllowLocalCommand allowed read-only shell")
	}

	t.Setenv("LUNE_SANDBOX", "off")
	envTool := CommandTool{Workspace: dir}
	res = envTool.Run(WithPermissionMode(context.Background(), string(PermissionModeReadOnly)), json.RawMessage(`{"command":"echo should-not-run"}`))
	if res.Err == nil {
		t.Fatal("CommandTool with LUNE_SANDBOX=off allowed read-only shell")
	}

	// Registry with AllowLocalCommands=true still blocks command in read-only mode (even during Plan mode),
	// while full-access + Plan mode follows the permission mode and exposes command.
	registry, err := NewDefaultRegistry(dir, RegistryOptions{AllowLocalCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if registry.ToolVisible("command") {
		t.Fatal("read-only mode exposed command when sandbox was disabled")
	}
	if status := registry.ToolAvailability(context.Background(), "command", "", true); status != ToolDeniedByPermissionMode {
		t.Fatalf("read-only + Plan mode status = %v, want ToolDeniedByPermissionMode", status)
	}
	if r := registry.Run(WithPlanMode(context.Background(), true), "command", json.RawMessage(`{"command":"echo no"}`)); r.Err == nil {
		t.Fatal("read-only mode executed command when sandbox was disabled")
	}
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	if status := registry.ToolAvailability(context.Background(), "command", "", true); status != ToolAvailable {
		t.Fatalf("full-access + Plan mode status = %v, want ToolAvailable", status)
	}
}
