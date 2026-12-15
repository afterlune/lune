package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	publictool "github.com/afterlune/lune/core/tool"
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

func TestPlanModeBlocksSensitiveCredentialReadsEvenInFullAccess(t *testing.T) {
	ws := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	sshDir := filepath.Join(homeDir, ".ssh")
	awsDir := filepath.Join(homeDir, ".aws")
	luneDir := filepath.Join(homeDir, ".lune")
	for _, d := range []string{sshDir, awsDir, luneDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sshKey := filepath.Join(sshDir, "id_ed25519")
	pgpass := filepath.Join(homeDir, ".pgpass")
	awsCreds := filepath.Join(awsDir, "credentials")
	luneAuth := filepath.Join(luneDir, "auth.json")
	for _, f := range []string{sshKey, pgpass, awsCreds, luneAuth} {
		if err := os.WriteFile(f, []byte("secret-value"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	registry, err := NewDefaultRegistry(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	// Normal full-access allows reading external files.
	readArgs, _ := json.Marshal(map[string]string{"path": pgpass})
	if res := registry.Run(context.Background(), "read_file", readArgs); res.Err != nil {
		t.Fatalf("normal full-access read_file(%q) failed: %v", pgpass, res.Err)
	}

	// Plan mode blocks sensitive credentials even under full-access!
	planCtx := WithPlanMode(context.Background(), true)
	for _, secretPath := range []string{sshKey, pgpass, awsCreds, luneAuth} {
		args, _ := json.Marshal(map[string]string{"path": secretPath})
		if res := registry.Run(planCtx, "read_file", args); res.Err == nil || !strings.Contains(res.Err.Error(), "sensitive credential") {
			t.Fatalf("Plan mode read_file(%q) under full-access was not blocked: err=%v", secretPath, res.Err)
		}
	}
}

func TestPlanModeRecursiveFileToolsSkipSensitiveCredentials(t *testing.T) {
	ws := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	for _, dir := range []string{
		filepath.Join(homeDir, ".ssh"),
		filepath.Join(homeDir, ".aws"),
		filepath.Join(homeDir, ".config", "gcloud"),
		filepath.Join(homeDir, "docs"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".pgpass"), []byte("secret-pgpass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".ssh", "id_rsa"), []byte("secret-ssh-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".aws", "credentials"), []byte("secret-aws-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".config", "gcloud", "creds.json"), []byte("secret-gcloud\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "docs", "notes.txt"), []byte("secret-doc-note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".config", "settings.toml"), []byte("ok = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink pointing from non-credential subdir into sensitive credential file.
	_ = os.Symlink(filepath.Join(homeDir, ".ssh", "id_rsa"), filepath.Join(homeDir, "docs", "key_link.txt"))

	registry, err := NewDefaultRegistry(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	planCtx := WithPlanMode(context.Background(), true)

	// 1. Recursive grep on $HOME must return only docs/notes.txt and skip credentials + symlink.
	grepArgs, _ := json.Marshal(map[string]any{"pattern": "secret", "path": homeDir, "offset": 0, "limit": 10})
	grepRes := registry.Run(planCtx, "grep", grepArgs)
	if grepRes.Err != nil {
		t.Fatalf("Plan grep on HOME failed: %v", grepRes.Err)
	}
	if !strings.Contains(grepRes.Output, "notes.txt") ||
		strings.Contains(grepRes.Output, ".pgpass") ||
		strings.Contains(grepRes.Output, "id_rsa") ||
		strings.Contains(grepRes.Output, "credentials") ||
		strings.Contains(grepRes.Output, "gcloud") ||
		strings.Contains(grepRes.Output, "key_link") ||
		strings.Contains(grepRes.Output, "secret-ssh-key") {
		t.Fatalf("Plan grep leaked sensitive entries: %s", grepRes.Output)
	}

	// 2. Recursive glob on $HOME must omit sensitive files/dirs and symlinks to credentials.
	globArgs, _ := json.Marshal(map[string]any{"pattern": "**/*", "path": homeDir, "offset": 0, "limit": 50})
	globRes := registry.Run(planCtx, "glob", globArgs)
	if globRes.Err != nil {
		t.Fatalf("Plan glob on HOME failed: %v", globRes.Err)
	}
	for _, forbidden := range []string{".pgpass", ".ssh", "id_rsa", ".aws", "gcloud", "key_link"} {
		if strings.Contains(globRes.Output, forbidden) {
			t.Fatalf("Plan glob leaked %q in output:\n%s", forbidden, globRes.Output)
		}
	}
	if !strings.Contains(globRes.Output, "notes.txt") {
		t.Fatalf("Plan glob missed expected file notes.txt: %s", globRes.Output)
	}

	// 3. list_dir on $HOME and $HOME/.config must filter sensitive entries before pagination.
	listHomeArgs, _ := json.Marshal(map[string]any{"path": homeDir, "offset": 0, "limit": 2})
	listHomeRes := registry.Run(planCtx, "list_dir", listHomeArgs)
	if listHomeRes.Err != nil {
		t.Fatalf("Plan list_dir HOME failed: %v", listHomeRes.Err)
	}
	for _, forbidden := range []string{".pgpass", ".ssh", ".aws"} {
		if strings.Contains(listHomeRes.Output, forbidden) {
			t.Fatalf("Plan list_dir HOME leaked %q: %s", forbidden, listHomeRes.Output)
		}
	}
	if !strings.Contains(listHomeRes.Output, "[end of results]") {
		t.Fatalf("Plan list_dir pagination counted filtered entries (expected end of results for 2 non-sensitive entries .config and docs): %s", listHomeRes.Output)
	}

	listCfgArgs, _ := json.Marshal(map[string]any{"path": filepath.Join(homeDir, ".config"), "offset": 0, "limit": 10})
	listCfgRes := registry.Run(planCtx, "list_dir", listCfgArgs)
	if listCfgRes.Err != nil {
		t.Fatalf("Plan list_dir .config failed: %v", listCfgRes.Err)
	}
	if strings.Contains(listCfgRes.Output, "gcloud") || !strings.Contains(listCfgRes.Output, "settings.toml") {
		t.Fatalf("Plan list_dir .config unexpected output: %s", listCfgRes.Output)
	}

	// 4. Direct access to sensitive file/dir or symlink pointing into sensitive file MUST error.
	for _, direct := range []struct {
		tool string
		path string
	}{
		{"read_file", filepath.Join(homeDir, "docs", "key_link.txt")},
		{"grep", filepath.Join(homeDir, ".pgpass")},
		{"grep", filepath.Join(homeDir, ".ssh")},
		{"list_dir", filepath.Join(homeDir, ".ssh")},
	} {
		args, _ := json.Marshal(map[string]any{"path": direct.path, "pattern": "secret", "offset": 0, "limit": 10})
		if direct.tool == "read_file" {
			args, _ = json.Marshal(map[string]any{"path": direct.path, "start_line": 1, "limit": 10})
		} else if direct.tool == "list_dir" {
			args, _ = json.Marshal(map[string]any{"path": direct.path})
		}
		if res := registry.Run(planCtx, direct.tool, args); res.Err == nil || !strings.Contains(res.Err.Error(), "sensitive credential") {
			t.Fatalf("direct %s(%q) in Plan mode did not fail explicitly: err=%v", direct.tool, direct.path, res.Err)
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

func TestSymlinkedSensitiveCredentialRootsBlockedByBothPaths(t *testing.T) {
	ws := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	vaultDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)

	realSSH := filepath.Join(vaultDir, "ssh-store")
	realPGPass := filepath.Join(vaultDir, "pgpass-store")
	if err := os.MkdirAll(realSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realSSH, "id_ed25519"), []byte("top-secret-ssh"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realPGPass, []byte("top-secret-pg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "public.txt"), []byte("top-secret-unrelated-doc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSSH, filepath.Join(homeDir, ".ssh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPGPass, filepath.Join(homeDir, ".pgpass")); err != nil {
		t.Fatal(err)
	}

	registry, err := NewDefaultRegistry(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	planCtx := WithPlanMode(context.Background(), true)

	// Direct reads via BOTH ~/.ssh/... and resolved external vault path MUST fail!
	for _, secret := range []string{
		filepath.Join(homeDir, ".ssh", "id_ed25519"),
		filepath.Join(realSSH, "id_ed25519"),
		filepath.Join(homeDir, ".pgpass"),
		realPGPass,
	} {
		args, _ := json.Marshal(map[string]any{"path": secret, "start_line": 1, "limit": 10})
		if res := registry.Run(planCtx, "read_file", args); res.Err == nil || !strings.Contains(res.Err.Error(), "sensitive credential") {
			t.Fatalf("read_file(%q) in Plan mode did not block symlinked credential root: err=%v", secret, res.Err)
		}
	}

	// grep on external vaultDir must return public.txt ONLY and skip resolved ssh-store & pgpass-store!
	grepArgs, _ := json.Marshal(map[string]any{"pattern": "top-secret", "path": vaultDir, "offset": 0, "limit": 20})
	grepRes := registry.Run(planCtx, "grep", grepArgs)
	if grepRes.Err != nil {
		t.Fatalf("Plan grep on vaultDir failed: %v", grepRes.Err)
	}
	if !strings.Contains(grepRes.Output, "public.txt") || strings.Contains(grepRes.Output, "id_ed25519") || strings.Contains(grepRes.Output, "pgpass-store") {
		t.Fatalf("Plan grep on vaultDir leaked resolved symlinked credential targets:\n%s", grepRes.Output)
	}

	// Plan shell DeniedReadPaths & OverlapsSensitiveRoot must cover both logical and resolved paths.
	matcher := newSensitiveCredentialMatcher()
	if !matcher.OverlapsSensitiveRoot(vaultDir) {
		t.Fatalf("OverlapsSensitiveRoot(%q) = false, want true because ~/.ssh and ~/.pgpass resolve into it", vaultDir)
	}
	roots := matcher.SensitiveRoots()
	if !slices.Contains(roots, filepath.Join(homeDir, ".ssh")) || !slices.Contains(roots, realSSH) {
		t.Fatalf("SensitiveRoots missing logical or resolved .ssh path: %v", roots)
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

	// 2. list_dir batching with filtered entries must paginate cleanly without skewing limits.
	ws := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	luneDir := filepath.Join(homeDir, ".lune")
	if err := os.MkdirAll(luneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if err := os.WriteFile(filepath.Join(luneDir, fmt.Sprintf("auth-%d.json", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(homeDir, "alpha.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "beta.txt"), []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}

	registry, err := NewDefaultRegistry(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	listRes := registry.Run(WithPlanMode(context.Background(), true), "list_dir",
		json.RawMessage(fmt.Sprintf(`{"path":%q,"offset":0,"limit":2}`, luneDir)))
	if listRes.Err != nil {
		t.Fatalf("list_dir(.lune) failed: %v", listRes.Err)
	}
	if !strings.Contains(listRes.Output, "Directory is empty.") {
		t.Fatalf("list_dir(.lune) did not filter all auth* entries: %s", listRes.Output)
	}
}
