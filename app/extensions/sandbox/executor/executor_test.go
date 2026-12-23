package executor

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func canonicalTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func TestSandboxHelperPathRejectsPATHCandidateInsideWorkspace(t *testing.T) {
	workspace := canonicalTestDir(t)
	bin := filepath.Join(workspace, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	name := sandboxHelperName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, name), data, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, err = (SandboxedCommandExecutor{}).helperPath(workspace)
	if err == nil || !strings.Contains(err.Error(), "inside the workspace") {
		t.Fatalf("workspace PATH helper error = %v, want a fail-closed workspace rejection", err)
	}
}

func TestSandboxHelperPathResolvesPATHSymlinkBeforeWorkspaceCheck(t *testing.T) {
	workspace := canonicalTestDir(t)
	bin := filepath.Join(workspace, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	name := sandboxHelperName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(canonicalTestDir(t), name)
	data, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(bin, name)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	t.Setenv("PATH", bin)
	got, err := (SandboxedCommandExecutor{}).helperPath(workspace)
	if err != nil {
		t.Fatalf("helperPath rejected symlink target outside workspace: %v", err)
	}
	if got != outside {
		t.Fatalf("helperPath = %q, want resolved target %q", got, outside)
	}
}
