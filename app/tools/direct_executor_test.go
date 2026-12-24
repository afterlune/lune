package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestDirectCommandExecutorRunsCommands(t *testing.T) {
	executor := DirectCommandExecutor{}
	dir := t.TempDir()

	res, err := executor.Execute(context.Background(), publictool.CommandRequest{
		Command:   "echo hello-direct",
		Workspace: dir,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res.Output, "hello-direct") {
		t.Fatalf("expected output to contain 'hello-direct', got %q", res.Output)
	}
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %v", res.ExitCode)
	}
}

func TestDirectCommandStartsInWorkspaceEveryTime(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(command string) string {
		t.Helper()
		result, err := (DirectCommandExecutor{}).Execute(t.Context(), publictool.CommandRequest{Workspace: workspace, Command: command})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(result.Output)
	}
	run("cd child")
	pwd := "pwd"
	if runtime.GOOS == "windows" {
		pwd = "cd"
	}
	got, err := os.Stat(run(pwd))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(got, want) {
		t.Fatal("second invocation inherited the previous working directory")
	}
}

func TestIsSandboxDisabled(t *testing.T) {
	if !IsSandboxDisabled(true) {
		t.Errorf("expected IsSandboxDisabled(true) to be true")
	}

	t.Setenv("LUNE_SANDBOX", "off")
	if !IsSandboxDisabled(false) {
		t.Errorf("expected LUNE_SANDBOX=off to disable sandbox")
	}

	t.Setenv("LUNE_SANDBOX", "")
	t.Setenv("LUNE_NO_SANDBOX", "1")
	if !IsSandboxDisabled(false) {
		t.Errorf("expected LUNE_NO_SANDBOX=1 to disable sandbox")
	}

	// Hosts no longer parse these values themselves, so every accepted spelling has
	// to live here.
	t.Setenv("LUNE_NO_SANDBOX", "")
	t.Setenv("LUNE_SANDBOX", "no")
	if !IsSandboxDisabled(false) {
		t.Errorf("expected LUNE_SANDBOX=no to disable sandbox")
	}
	t.Setenv("LUNE_SANDBOX", "")
	t.Setenv("LUNE_NO_SANDBOX", "yes")
	if !IsSandboxDisabled(false) {
		t.Errorf("expected LUNE_NO_SANDBOX=yes to disable sandbox")
	}

	t.Setenv("LUNE_SANDBOX", "")
	t.Setenv("LUNE_NO_SANDBOX", "")
	if IsSandboxDisabled(false) {
		t.Errorf("expected sandbox to be enabled by default")
	}
}
