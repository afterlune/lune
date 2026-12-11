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
