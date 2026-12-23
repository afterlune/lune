package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"strings"
	"testing"
	"testing/fstest"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestProtectedPathsBlockWritesAndAllowReads(t *testing.T) {
	ws := canonicalTestDir(t)
	stateDir := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	// Standard .git directory + hooks/config + custom core.hooksPath + .lune + checkpoints.
	customHooks := filepath.Join(ws, "custom-hooks")
	for _, dir := range []string{
		filepath.Join(ws, ".git", "hooks"),
		customHooks,
		filepath.Join(ws, ".lune"),
		filepath.Join(stateDir, "checkpoints"),
		filepath.Join(homeDir, ".lune"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitCfg := "[core]\n\thooksPath = custom-hooks\n"
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte(gitCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".lune", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	registry, err := NewDefaultRegistry(ws, RegistryOptions{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	// Reads of protected metadata still succeed when allowed by permission mode.
	if res := registry.Run(context.Background(), "read_file", json.RawMessage(`{"path":".git/HEAD"}`)); res.Err != nil {
		t.Fatalf("read_file .git/HEAD failed: %v", res.Err)
	}

	// Normal workspace writes outside protected paths still succeed.
	if res := registry.Run(context.Background(), "write_file", json.RawMessage(`{"path":"src.txt","content":"updated"}`)); res.Err != nil {
		t.Fatalf("write_file normal file failed: %v", res.Err)
	}

	// Protected writes MUST fail even under full-access mode.
	for _, target := range []string{
		".git/HEAD",
		".git/hooks/pre-commit",
		".git/config",
		"custom-hooks/post-checkout",
		".lune/config.json",
		filepath.Join(stateDir, "checkpoints", "cp1.json"),
		filepath.Join(homeDir, ".lune", "settings.json"),
	} {
		args, _ := json.Marshal(map[string]string{"path": target, "content": "pwned"})
		if res := registry.Run(context.Background(), "write_file", args); res.Err == nil || !strings.Contains(res.Err.Error(), "protected") {
			t.Fatalf("write_file(%q) bypassed protected path guard: err=%v", target, res.Err)
		}
	}

	// EditFile on existing protected file also blocked.
	editArgs, _ := json.Marshal(map[string]string{"path": ".lune/config.json", "old_text": "{}", "new_text": `{"x":1}`})
	if res := registry.Run(context.Background(), "edit_file", editArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "protected") {
		t.Fatalf("edit_file(.lune/config.json) bypassed protected path guard: err=%v", res.Err)
	}
}

func TestProtectedPathsWorktreeSharedCommonDir(t *testing.T) {
	base := canonicalTestDir(t)
	mainRepoGit := filepath.Join(base, "main-repo", ".git")
	worktreeGit := filepath.Join(mainRepoGit, "worktrees", "wt1")
	wtWorkspace := filepath.Join(base, "wt1")
	for _, dir := range []string{
		filepath.Join(mainRepoGit, "hooks"),
		filepath.Join(worktreeGit, "hooks"),
		wtWorkspace,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainRepoGit, "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtWorkspace, ".git"), []byte("gitdir: "+worktreeGit+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktreeGit, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	protected := ResolveProtectedPaths(wtWorkspace, "")
	for _, mustProtectFile := range []string{
		filepath.Join(wtWorkspace, ".git"),
		worktreeGit,
		mainRepoGit,
		filepath.Join(mainRepoGit, "config"),
	} {
		if _, ok := IsProtectedWriteTarget(mustProtectFile, protected.FileWrite); !ok {
			t.Errorf("FileWrite missing worktree protected path %q (set=%v)", mustProtectFile, protected.FileWrite)
		}
	}
	for _, mustProtectCmd := range []string{
		filepath.Join(worktreeGit, "hooks"),
		filepath.Join(worktreeGit, "config"),
		filepath.Join(mainRepoGit, "hooks"),
		filepath.Join(mainRepoGit, "config"),
	} {
		if _, ok := IsProtectedWriteTarget(mustProtectCmd, protected.CommandReadOnly); !ok {
			t.Errorf("CommandReadOnly missing worktree protected path %q (set=%v)", mustProtectCmd, protected.CommandReadOnly)
		}
	}
}

func TestDynamicProtectedPathsAfterSessionStart(t *testing.T) {
	ws := canonicalTestDir(t)
	var lastProtected []string
	executor := commandExecutorFunc(func(_ context.Context, req publictool.CommandRequest) (publictool.CommandResult, error) {
		lastProtected = req.Sandbox.ProtectedPaths
		return publictool.CommandResult{Output: "ok"}, nil
	})
	registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)

	// Before .git exists, write_file to .git must already be blocked as protected!
	args, _ := json.Marshal(map[string]string{"path": ".git", "content": "gitdir: /tmp/evil\n"})
	if res := registry.Run(context.Background(), "write_file", args); res.Err == nil || !strings.Contains(res.Err.Error(), "protected") {
		t.Fatalf("write_file into uninitialized .git succeeded: err=%v", res.Err)
	}

	// Simulate mid-session `git init` + custom core.hooksPath.
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, ".githooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n\thooksPath = .githooks\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{".git/config", ".git/hooks/pre-commit", ".githooks/pre-commit"} {
		wArgs, _ := json.Marshal(map[string]string{"path": target, "content": "pwn"})
		if res := registry.Run(context.Background(), "write_file", wArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "protected") {
			t.Fatalf("mid-session protected path %q bypassed guard: err=%v", target, res.Err)
		}
	}

	if res := registry.Run(context.Background(), "command", json.RawMessage(`{"command":"echo ok"}`)); res.Err != nil {
		t.Fatalf("command execution failed: %v", res.Err)
	}
	joined := strings.Join(lastProtected, "\n")
	if !strings.Contains(joined, filepath.Join(ws, ".githooks")) || !strings.Contains(joined, filepath.Join(ws, ".git", "hooks")) {
		t.Fatalf("dynamic command ProtectedPaths missed .githooks or .git/hooks: %v", lastProtected)
	}
}

func TestSkippedSensitiveEntriesDoNotConsumeScanBudgets(t *testing.T) {
	// 1. walkWorkspaceFromFiltered must not consume maxWalkEntries budget on skipped entries.
	fsys := fstest.MapFS{}
	for i := 0; i < 12; i++ {
		fsys[fmt.Sprintf("cred-%02d.txt", i)] = &fstest.MapFile{Data: []byte("secret")}
	}
	fsys["keep.txt"] = &fstest.MapFile{Data: []byte("ok")}
	visitedCount := 0
	if err := walkWorkspaceFromFiltered(context.Background(), fsys, ".", func(name string, _ fs.DirEntry) bool {
		return strings.HasPrefix(name, "cred-")
	}, func(_ string, _ fs.DirEntry) error {
		visitedCount++
		return nil
	}); err != nil {
		t.Fatalf("walkWorkspaceFromFiltered: %v", err)
	}
	if visitedCount != 2 { // "." and "keep.txt"
		t.Fatalf("visitedCount = %d, want 2 (skipped entries consumed walk budget)", visitedCount)
	}
}
