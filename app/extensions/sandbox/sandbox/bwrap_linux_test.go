//go:build linux && (amd64 || arm64)

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestBuildBwrapArgsPlanAndProtectedPaths(t *testing.T) {
	ws := t.TempDir()
	hooks := filepath.Join(ws, ".git", "hooks")
	luneDir := filepath.Join(ws, ".lune")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(luneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tempDir := t.TempDir()
	cacheDir := t.TempDir()
	paths := resolvedSandboxPaths{
		Workspace: ws,
		TempDir:   tempDir,
		CacheDir:  cacheDir,
		HomeDir:   tempDir,
	}

	// 1. Plan mode (ReadOnlyWorkspace + Network=false + IsolateHostRuntime=true)
	planArgs, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:     "workspace",
			Workspace:          ws,
			ProtectedPaths:     []string{hooks, luneDir},
			ReadOnlyWorkspace:  true,
			Network:            false,
			IsolateHostRuntime: true,
		},
	}, paths)
	if err != nil {
		t.Fatalf("buildBwrapArgs plan: %v", err)
	}
	if !slices.Contains(planArgs, "--unshare-net") || !slices.Contains(planArgs, "--unshare-user") || !slices.Contains(planArgs, "--unshare-pid") {
		t.Fatalf("plan bwrap args missing namespace flags: %v", planArgs)
	}
	if !hasArgTriple(planArgs, "--ro-bind", ws, ws) {
		t.Fatalf("plan bwrap args missing workspace --ro-bind: %v", planArgs)
	}
	if hasArgTriple(planArgs, "--ro-bind", "/var/run", "/var/run") || hasArgTriple(planArgs, "--ro-bind", "/run", "/run") {
		t.Fatalf("plan bwrap args exposed host /run or /var/run: %v", planArgs)
	}

	// 2. Normal mode overlays ProtectedPaths as --ro-bind after writable --bind workspace.
	normalArgs, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:    "workspace",
			Workspace:         ws,
			ProtectedPaths:    []string{hooks, luneDir},
			ReadOnlyWorkspace: false,
			Network:           true,
		},
	}, paths)
	if err != nil {
		t.Fatalf("buildBwrapArgs normal: %v", err)
	}
	if slices.Contains(normalArgs, "--unshare-net") {
		t.Fatalf("normal networked args unexpectedly set --unshare-net: %v", normalArgs)
	}
	if !hasArgTriple(normalArgs, "--bind", ws, ws) {
		t.Fatalf("normal bwrap args missing workspace --bind: %v", normalArgs)
	}
	if !hasArgTriple(normalArgs, "--ro-bind", hooks, hooks) || !hasArgTriple(normalArgs, "--ro-bind", luneDir, luneDir) {
		t.Fatalf("normal bwrap args missing protected --ro-bind overlays: %v", normalArgs)
	}
}

func TestHostReadOnlyUsesExistingRuntimeLinks(t *testing.T) {
	ws := t.TempDir()
	paths := resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir()}
	req := publictool.CommandRequest{Workspace: ws, Command: "true", Sandbox: publictool.SandboxPolicy{
		Workspace: ws, PermissionMode: "workspace", HostReadOnly: true, ReadOnlyWorkspace: true,
	}}
	args, err := buildBwrapArgs("/usr/bin/lune-sandbox", req, paths)
	if err != nil {
		t.Fatal(err)
	}
	if !hasArgTriple(args, "--ro-bind", "/", "/") || !hasArgTriple(args, "--ro-bind", ws, ws) || slices.Contains(args, "--symlink") || !slices.Contains(args, "--unshare-net") {
		t.Fatal("read-only host mounts must retain the workspace and network limits without recreating links", args)
	}
}

func TestLinuxSandboxDiagnosticsNonEmpty(t *testing.T) {
	diag := Diagnostics()
	if diag.Backend == "" {
		t.Fatal("sandbox.Diagnostics().Backend is empty")
	}
	if diag.BwrapAvailable != (diag.Backend == "bwrap+landlock+seccomp") {
		t.Fatalf("inconsistent Diagnostics: %+v", diag)
	}
	if !diag.BwrapAvailable && diag.BwrapUnavailableReason == "" {
		t.Fatalf("fallback diagnostics missing BwrapUnavailableReason: %+v", diag)
	}
}

func hasArgTriple(args []string, a, b, c string) bool {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == a && args[i+1] == b && args[i+2] == c {
			return true
		}
	}
	return false
}

func TestBwrapRejectsWriteGrantsAndFullAccessWhenReadOnlyWorkspace(t *testing.T) {
	ws := t.TempDir()
	ext := t.TempDir()
	paths := resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir(), CacheDir: t.TempDir(), HomeDir: t.TempDir()}

	if _, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:    "full-access",
			Workspace:         ws,
			ReadOnlyWorkspace: true,
		},
	}, paths); err == nil {
		t.Fatal("expected error for ReadOnlyWorkspace + full-access")
	}

	if _, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:    "workspace",
			Workspace:         ws,
			ReadOnlyWorkspace: true,
			Grants:            []publictool.PathGrant{{Path: ext, Access: publictool.PathReadWrite}},
		},
	}, paths); err == nil {
		t.Fatal("expected error for ReadOnlyWorkspace + PathReadWrite grant")
	}
}

func TestBwrapProtectedPathsOrderAndErrorHandling(t *testing.T) {
	ws := t.TempDir()
	hooks := filepath.Join(ws, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	paths := resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir(), CacheDir: t.TempDir(), HomeDir: t.TempDir()}

	// Protected --ro-bind must come AFTER grant --bind so grants cannot shadow protection.
	args, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			Workspace:      ws,
			Grants:         []publictool.PathGrant{{Path: ws, Access: publictool.PathReadWrite}},
			ProtectedPaths: []string{hooks, filepath.Join(ws, "does-not-exist")},
			Network:        true,
		},
	}, paths)
	if err != nil {
		t.Fatalf("buildBwrapArgs with valid + missing protected path failed: %v", err)
	}
	bindIdx := indexArgTriple(args, "--bind", ws, ws)
	protIdx := indexArgTriple(args, "--ro-bind", hooks, hooks)
	if bindIdx < 0 || protIdx <= bindIdx {
		t.Fatalf("protected overlay must come after writable grant bind (bindIdx=%d protIdx=%d): %v", bindIdx, protIdx, args)
	}

	// Dangling symlink at a protected path must fail closed (not silently ignored).
	dangling := filepath.Join(ws, "dangling-hooks")
	if err := os.Symlink(filepath.Join(ws, "nonexistent-target"), dangling); err != nil {
		t.Fatal(err)
	}
	if _, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "echo hi",
		Workspace: ws,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode: "workspace",
			Workspace:      ws,
			ProtectedPaths: []string{dangling},
			Network:        true,
		},
	}, paths); err == nil || !strings.Contains(err.Error(), "resolve protected path") {
		t.Fatalf("expected error on dangling symlink protected path, got %v", err)
	}
}

func TestBwrapMasksDeniedReadPathsInsideWorkspace(t *testing.T) {
	fakeHome := t.TempDir()
	sshDir := filepath.Join(fakeHome, ".ssh")
	pgpass := filepath.Join(fakeHome, ".pgpass")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pgpass, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := resolvedSandboxPaths{Workspace: fakeHome, TempDir: t.TempDir(), CacheDir: t.TempDir(), HomeDir: t.TempDir()}
	args, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "ls",
		Workspace: fakeHome,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:    "workspace",
			Workspace:         fakeHome,
			ReadOnlyWorkspace: true,
			DeniedReadPaths:   []string{sshDir, pgpass, "/nonexistent/.aws"},
		},
	}, paths)
	if err != nil {
		t.Fatalf("buildBwrapArgs with DeniedReadPaths failed: %v", err)
	}
	if !hasArgPair(args, "--tmpfs", sshDir) {
		t.Fatalf("expected --tmpfs %s in args: %v", sshDir, args)
	}
	if !hasArgTriple(args, "--ro-bind", "/dev/null", pgpass) {
		t.Fatalf("expected --ro-bind /dev/null %s in args: %v", pgpass, args)
	}
}

func TestBwrapRejectsWorkspaceOrGrantInsideDeniedReadPath(t *testing.T) {
	fakeHome := t.TempDir()
	sshDir := filepath.Join(fakeHome, ".ssh")
	sshSub := filepath.Join(sshDir, "keys")
	awsSub := filepath.Join(fakeHome, ".aws", "sso")
	for _, d := range []string{sshSub, awsSub} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	denied := []string{sshDir, filepath.Join(fakeHome, ".aws")}
	normalWS := t.TempDir()

	for _, ws := range []string{sshDir, sshSub} {
		paths := resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir(), CacheDir: t.TempDir(), HomeDir: t.TempDir()}
		if _, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
			Command:   "pwd",
			Workspace: ws,
			Sandbox: publictool.SandboxPolicy{
				PermissionMode:    "workspace",
				Workspace:         ws,
				ReadOnlyWorkspace: true,
				DeniedReadPaths:   denied,
			},
		}, paths); err == nil || !strings.Contains(err.Error(), "sensitive credential") {
			t.Fatalf("buildBwrapArgs allowed workspace %q inside denied dir: err=%v", ws, err)
		}
	}

	paths := resolvedSandboxPaths{Workspace: normalWS, TempDir: t.TempDir(), CacheDir: t.TempDir(), HomeDir: t.TempDir()}
	if _, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Command:   "ls",
		Workspace: normalWS,
		Sandbox: publictool.SandboxPolicy{
			PermissionMode:    "workspace",
			Workspace:         normalWS,
			ReadOnlyWorkspace: true,
			Grants:            []publictool.PathGrant{{Path: awsSub, Access: publictool.PathRead}},
			DeniedReadPaths:   denied,
		},
	}, paths); err == nil || !strings.Contains(err.Error(), "sensitive credential") {
		t.Fatalf("buildBwrapArgs allowed grant %q inside denied dir: err=%v", awsSub, err)
	}
}

func indexArgTriple(args []string, a, b, c string) int {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == a && args[i+1] == b && args[i+2] == c {
			return i
		}
	}
	return -1
}

func hasArgPair(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}

func TestFullAccessRootBindPrecedesPseudoFilesystems(t *testing.T) {
	ws := t.TempDir()
	args, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Workspace: ws, Command: "echo ok >/dev/null", Sandbox: publictool.SandboxPolicy{PermissionMode: "full-access", Workspace: ws, Network: true},
	}, resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	assertRootBindBeforePseudoFilesystems(t, args, "--bind", "/", "/")
	if slices.Contains(args, "--dev-bind") {
		t.Fatalf("full-access args enumerate devices: %v", args)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "/dev/") {
			t.Fatalf("full-access args hardcode a device path %q: %v", arg, args)
		}
	}
	if slices.Contains(args, "--tmpfs") {
		t.Fatalf("full-access args mount a private /tmp: %v", args)
	}

	hostReadArgs, err := buildBwrapArgs("/usr/bin/lune-sandbox", publictool.CommandRequest{
		Workspace: ws, Command: "echo ok", Sandbox: publictool.SandboxPolicy{PermissionMode: "workspace", Workspace: ws, Network: true, HostReadOnly: true},
	}, resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	assertRootBindBeforePseudoFilesystems(t, hostReadArgs, "--ro-bind", "/", "/")
}

func assertRootBindBeforePseudoFilesystems(t *testing.T, args []string, bindFlag, rootArg, rootTarget string) {
	t.Helper()
	root := argTripleIndex(args, bindFlag, rootArg, rootTarget)
	proc := argPairIndex(args, "--proc", "/proc")
	dev := argPairIndex(args, "--dev", "/dev")
	if root < 0 || proc < 0 || dev < 0 {
		t.Fatalf("missing root bind or pseudo filesystem mounts: %v", args)
	}
	if root > proc || root > dev {
		t.Fatalf("root bind at %d masks pseudo filesystems (proc=%d dev=%d): %v", root, proc, dev, args)
	}
}

func argTripleIndex(args []string, a, b, c string) int {
	for i := 0; i+2 < len(args); i++ {
		if args[i] == a && args[i+1] == b && args[i+2] == c {
			return i
		}
	}
	return -1
}

func argPairIndex(args []string, a, b string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return i
		}
	}
	return -1
}

func TestMinimalRuntimeExposesOnlyPrivateRoots(t *testing.T) {
	ws := t.TempDir()
	external, toolchain := t.TempDir(), t.TempDir()
	internal := filepath.Join(ws, ".lune")
	if err := os.Mkdir(internal, 0700); err != nil {
		t.Fatal(err)
	}
	paths := resolvedSandboxPaths{Workspace: ws, TempDir: t.TempDir(), CacheDir: t.TempDir()}
	policy := publictool.SandboxPolicy{MinimalRuntime: true, Workspace: ws, PermissionMode: "workspace", ProtectedPaths: []string{external, internal}, CommandToolchainPaths: []string{toolchain}}
	req := publictool.CommandRequest{Command: "go version", Workspace: ws, Sandbox: policy}
	args, err := buildBwrapArgs("/tmp/trusted-helper", req, paths)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{external, "/", "/opt", "/usr", "/etc", "/home", "/run", "/var/cache"} {
		if slices.Contains(args, path) {
			t.Fatalf("unexpected host mount %q", path)
		}
	}
	if !slices.Contains(args, "--unshare-net") || !hasArgTriple(args, "--ro-bind", internal, internal) || !hasArgTriple(args, "--ro-bind", toolchain, minimalToolchainPath(0)) {
		t.Fatalf("lost isolation %q", args)
	}
	for _, invalid := range []func(*publictool.CommandRequest){
		func(r *publictool.CommandRequest) { r.Sandbox.HostReadOnly = true },
		func(r *publictool.CommandRequest) { r.Sandbox.Network = true },
		func(r *publictool.CommandRequest) { r.Sandbox.PermissionMode = "full-access" },
		func(r *publictool.CommandRequest) {
			r.Sandbox.Grants = []publictool.PathGrant{{Path: external, Access: publictool.PathRead}}
		},
		func(r *publictool.CommandRequest) { r.Background = true },
		func(r *publictool.CommandRequest) { r.Terminal = &publictool.TerminalSize{} },
	} {
		attempt := req
		invalid(&attempt)
		if _, err := buildBwrapArgs("/tmp/helper", attempt, paths); err == nil {
			t.Errorf("accepted incompatible isolation %+v", attempt)
		}
	}
}
