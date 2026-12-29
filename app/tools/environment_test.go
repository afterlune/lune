package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type environmentExecutor struct{ commandExecutorFunc }

func (environmentExecutor) LocalCommandEnvironment(roots []string) (string, string) {
	return "test-shell", strings.Join(roots, string(os.PathListSeparator))
}

func TestEnvironmentScope(t *testing.T) {
	set, err := NewToolset(ToolsetOptions{Workspace: t.TempDir(), CommandExecutor: environmentExecutor{}})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(context.Background())
	snapshot := func() Environment { return set.Environment("first", "workspace", true) }
	if got := snapshot(); got.Shell != "test-shell" || got.FreshShellInWorkspace || got.Found != "" || got.Missing != "" {
		t.Fatal(got)
	}
	root := t.TempDir()
	if err := set.SetCommandToolchainPaths([]string{root}); err != nil {
		t.Fatal(err)
	}
	if got, err := set.tools["command"].(CommandTool).currentToolchainPaths(); err != nil || len(got) != 1 || got[0] != set.CommandToolchainPaths()[0] {
		t.Fatal("registered command has stale toolchain paths")
	}
	before := snapshot()
	if !strings.Contains(before.Missing, "rg") {
		t.Fatal(before)
	}
	name := "rg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(root, name), nil, 0700); err != nil {
		t.Fatal(err)
	}
	if got := set.Environment("second", "workspace", true); got.Found != name {
		t.Fatal(got)
	}
	if got := snapshot(); got != before {
		t.Fatalf("same turn changed: %+v", got)
	}
	if got := set.Environment("first", "workspace", false); got.Workspace == "" || got.Shell != "" || got.Missing != "" {
		t.Fatal(got)
	}
	if got := set.Environment("first", "read-only", true); got.Found != name {
		t.Fatal(got)
	}
	set.ForgetEnvironment("first")
	if len(set.environments) != 1 {
		t.Fatal("wrong scope released")
	}
	rebind, err := set.PrepareWorkspaceRebind(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rebind.Commit()
	if len(set.environments) != 0 {
		t.Fatal("workspace rebind retained snapshots")
	}
}

func TestEnvironmentUsesExecutorPath(t *testing.T) {
	for _, exec := range []publictool.CommandExecutor{DirectCommandExecutor{}, executor.SandboxedCommandExecutor{}} {
		set, err := NewToolset(ToolsetOptions{Workspace: t.TempDir(), CommandExecutor: exec})
		if err != nil {
			t.Fatal(err)
		}
		defer set.Close(context.Background())
		if !set.Environment("turn", "workspace", true).FreshShellInWorkspace || set.Environment("turn", "workspace", false).FreshShellInWorkspace {
			t.Fatalf("%T shell facts disagree with command visibility", exec)
		}
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	direct, host := (DirectCommandExecutor{}).LocalCommandEnvironment(nil)
	shell, path := (executor.SandboxedCommandExecutor{}).LocalCommandEnvironment(nil)
	if host != dir {
		t.Fatal("direct PATH mismatch")
	}
	switch runtime.GOOS {
	case "windows":
		if direct != "cmd.exe" || shell != "powershell.exe" || path != dir {
			t.Fatal("unexpected Windows environment")
		}
	case "linux", "darwin":
		if direct != "/bin/sh" || shell != "/bin/sh" || strings.Contains(path, dir) {
			t.Fatal("sandbox inherited host PATH")
		}
	}
	_, path = (executor.SandboxedCommandExecutor{}).LocalCommandEnvironment([]string{dir})
	if !strings.Contains(path, dir) {
		t.Fatal("sandbox missing toolchain")
	}
}

func TestUnknownEnvironmentOmitted(t *testing.T) {
	set, err := NewToolset(ToolsetOptions{Workspace: t.TempDir(), CommandExecutor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
		t.Fatal("environment lookup ran a command")
		return publictool.CommandResult{}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(context.Background())
	if got := set.Environment("turn", "workspace", true); got.Workspace == "" || got.Shell != "" || got.Found != "" || got.Missing != "" {
		t.Fatal(got)
	}
	if found, missing := commandMatches("."); found != "" || missing != "" {
		t.Fatal("relative PATH reported as known")
	}
}
