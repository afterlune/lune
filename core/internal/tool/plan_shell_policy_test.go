package tool

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/sandbox"
	publictool "github.com/afterlune/lune/core/tool"
)

// Plan mode must ask the sandbox for a read-only workspace, no network, and
// host-runtime isolation, ignoring outer full-access privileges.
func TestPlanModeRequestsReadOnlyOfflineSandboxEvenInFullAccess(t *testing.T) {
	var captured publictool.SandboxPolicy
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		captured = request.Sandbox
		return publictool.CommandResult{Output: "ok"}, nil
	})
	dir := canonicalTestDir(t)
	registry, err := NewDefaultRegistry(dir, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	var approvals, autoReviews int
	registry.SetPermissionApprovalHandler(func(_ context.Context, _ PermissionRequest) bool {
		approvals++
		return true
	})
	registry.SetPermissionAutoReviewHandler(func(_ context.Context, _ PermissionRequest) (AutoReviewResult, error) {
		autoReviews++
		return AutoReviewResult{Decision: AutoReviewApprove, Reason: "safe"}, nil
	})

	ctx := WithPlanMode(context.Background(), true)
	res := registry.Run(ctx, "command", json.RawMessage(`{"command":"git status"}`))
	if runtime.GOOS == "windows" {
		if res.Err == nil {
			t.Fatal("windows plan shell must fail closed when read-only workspace sandbox is unsupported")
		}
		return
	}
	if res.Err != nil {
		t.Fatalf("run: %v", res.Err)
	}
	if approvals != 0 || autoReviews != 0 {
		t.Fatalf("plan sandbox command unexpectedly prompted/reviewed: approvals=%d reviews=%d", approvals, autoReviews)
	}
	if !captured.ReadOnlyWorkspace || captured.Network || !captured.IsolateHostRuntime {
		t.Fatalf("plan sandbox policy = %+v, want ReadOnlyWorkspace=true Network=false IsolateHostRuntime=true", captured)
	}
	if captured.PermissionMode != string(PermissionModeWorkspace) {
		t.Fatalf("plan sandbox mode = %q, want workspace", captured.PermissionMode)
	}
	if captured.HomeDir != "" {
		t.Fatalf("plan mode leaked HomeDir under full-access: %q", captured.HomeDir)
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
	if captured.ReadOnlyWorkspace || !captured.Network || captured.IsolateHostRuntime {
		t.Fatalf("normal mode policy changed: %+v", captured)
	}
}

func TestReadOnlyShellAndPlanModeFailClosedWithoutSandbox(t *testing.T) {
	dir := canonicalTestDir(t)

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

	// Registry with AllowLocalCommands=true must fail closed in Plan mode across read-only, workspace, auto, AND full-access.
	registry, err := NewDefaultRegistry(dir, RegistryOptions{AllowLocalCommands: true})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	for _, mode := range []PermissionMode{PermissionModeReadOnly, PermissionModeWorkspace, PermissionModeAuto, PermissionModeFullAccess} {
		if err := registry.SetPermissionMode(mode); err != nil {
			t.Fatal(err)
		}
		if res := registry.Run(WithPlanMode(context.Background(), true), "command", json.RawMessage(`{"command":"echo no"}`)); res.Err == nil {
			t.Fatalf("mode %s allowed un-sandboxed command in Plan mode", mode)
		}
	}
}

func TestDestructiveCommandsRequireIndependentExplicitConfirmation(t *testing.T) {
	dir := canonicalTestDir(t)
	var executed []string
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		executed = append(executed, request.Command)
		return publictool.CommandResult{Output: "ok"}, nil
	})
	registry, err := NewDefaultRegistry(dir, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()

	store := NewSessionApprovalStore(nil)
	ctx := WithSessionApprovalStore(context.Background(), store)

	for _, tc := range []struct {
		name string
		mode PermissionMode
		cmd  string
	}{
		{name: "full-access drop database", mode: PermissionModeFullAccess, cmd: `psql -c "DROP DATABASE production"`},
		{name: "auto flushall skips auto-review", mode: PermissionModeAuto, cmd: `redis-cli FLUSHALL`},
		{name: "workspace docker volume down", mode: PermissionModeWorkspace, cmd: `docker compose down -v`},
		{name: "auto prisma reset", mode: PermissionModeAuto, cmd: `npx prisma migrate reset --force`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := registry.SetPermissionMode(tc.mode); err != nil {
				t.Fatal(err)
			}
			var prompts, autoReviews int
			var lastReq PermissionRequest
			allow := false
			registry.SetPermissionApprovalDecisionHandler(func(_ context.Context, req PermissionRequest) ApprovalDecision {
				prompts++
				lastReq = req
				if allow {
					return ApprovalAllowOnce
				}
				return ApprovalDeny
			})
			registry.SetPermissionAutoReviewHandler(func(_ context.Context, _ PermissionRequest) (AutoReviewResult, error) {
				autoReviews++
				return AutoReviewResult{Decision: AutoReviewApprove, Reason: "must not be called"}, nil
			})

			args, _ := json.Marshal(map[string]string{"command": tc.cmd})
			if res := registry.Run(ctx, "command", args); res.Err == nil {
				t.Fatal("destructive command ran despite deny")
			}
			if prompts != 1 || autoReviews != 0 || !lastReq.RequireExplicitConfirmation {
				t.Fatalf("prompts=%d autoReviews=%d explicit=%t", prompts, autoReviews, lastReq.RequireExplicitConfirmation)
			}

			// Even pre-populating SessionApprovalStore must not bypass explicit confirmation.
			store.Add(publictool.SessionApproval{
				Tool:        "command",
				Arguments:   NormalizeArguments(args),
				Fingerprint: registry.executionFingerprint(CommandTool{}, tc.mode),
			})
			allow = true
			if res := registry.Run(ctx, "command", args); res.Err != nil {
				t.Fatalf("confirmed destructive command failed: %v", res.Err)
			}
			if prompts != 2 || autoReviews != 0 {
				t.Fatalf("second run prompts=%d autoReviews=%d, want 2/0", prompts, autoReviews)
			}

			// Durable approval mode suspends with RequireExplicitConfirmation=true.
			if res := registry.Run(WithDurableApproval(ctx, true), "command", args); res.Err == nil {
				t.Fatal("durable mode did not suspend on destructive command")
			}

			// Non-interactive mode returns ExecutionBlockerError.
			if res := registry.Run(publictool.WithNoInteractiveDecisions(ctx, true), "command", args); res.Err == nil {
				t.Fatal("no-interactive mode did not block destructive command")
			}
		})
	}
	if len(executed) != 4 {
		t.Fatalf("executed commands = %d, want 4", len(executed))
	}
}

func TestRealLinuxSandboxEnforcesPlanIsolationPromises(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux real sandbox integration verification only runs on Linux")
	}
	helper := sandboxHelperForTest(t)
	ws := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("DATABASE_URL", "postgres://user:pass@127.0.0.1:5432/prod")
	secretFile := filepath.Join(homeDir, ".pgpass")
	if err := os.WriteFile(secretFile, []byte("127.0.0.1:5432:*:postgres:secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Real host TCP listener simulating local database port.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			conn, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	// Real host Unix domain socket in a temp directory simulating a host daemon socket.
	sockDir := canonicalTestDir(t)
	sockPath := filepath.Join(sockDir, "db.sock")
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unixLn.Close()
	go func() {
		for {
			conn, err := unixLn.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	registry, err := NewDefaultRegistry(ws, RegistryOptions{SandboxHelperPath: helper})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	planCtx := WithPlanMode(context.Background(), true)

	// 1. Workspace writes MUST fail, while $TMPDIR writes MUST succeed.
	cmdScript := strings.Join([]string{
		`if touch workspace_write_probe 2>/dev/null; then echo "WS_WRITABLE"; exit 11; fi`,
		`echo ok > "$TMPDIR/plan_probe.txt" || { echo "TMP_FAILED"; exit 12; }`,
		`if cat "` + secretFile + `" 2>/dev/null; then echo "HOME_SECRET_READ"; exit 13; fi`,
		`if [ -n "${DATABASE_URL:-}" ]; then echo "ENV_LEAKED"; exit 14; fi`,
		`if ls /var/run >/dev/null 2>&1; then echo "VAR_RUN_EXPOSED"; exit 15; fi`,
		`echo "ALL_FS_ISOLATION_OK"`,
	}, "\n")
	args, _ := json.Marshal(map[string]string{"command": cmdScript})
	res := registry.Run(planCtx, "command", args)
	if res.Err != nil || !strings.Contains(res.Output, "ALL_FS_ISOLATION_OK") {
		t.Fatalf("Plan Linux sandbox isolation check failed: err=%v output=%q", res.Err, res.Output)
	}
	if _, err := os.Stat(filepath.Join(ws, "workspace_write_probe")); !os.IsNotExist(err) {
		t.Fatalf("workspace file was unexpectedly created: %v", err)
	}

	// 2. Host TCP listener & Unix socket MUST be unreachable from inside Plan sandbox.
	tcpAddr := tcpLn.Addr().(*net.TCPAddr)
	probeNet := `python3 -c 'import socket, sys
try:
    s = socket.socket()
    s.settimeout(1)
    s.connect(("127.0.0.1", ` + jsonNumber(tcpAddr.Port) + `))
    print("TCP_CONNECTED")
    sys.exit(21)
except Exception as e:
    print("TCP_BLOCKED", type(e).__name__)
try:
    u = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    u.connect("` + sockPath + `")
    print("UNIX_CONNECTED")
    sys.exit(22)
except Exception as e:
    print("UNIX_BLOCKED", type(e).__name__)
'`
	netArgs, _ := json.Marshal(map[string]string{"command": probeNet})
	netRes := registry.Run(planCtx, "command", netArgs)
	if !strings.Contains(netRes.Output, "TCP_BLOCKED") || !strings.Contains(netRes.Output, "UNIX_BLOCKED") {
		if !strings.Contains(netRes.Output, "python3: not found") {
			t.Fatalf("Plan Linux sandbox network/socket isolation check failed: err=%v output=%q", netRes.Err, netRes.Output)
		}
	}

	// 3. When Bubblewrap is active on the host, verify Normal-mode protected paths are EROFS.
	if sandbox.Diagnostics().BwrapAvailable {
		hooksDir := filepath.Join(ws, ".git", "hooks")
		if err := os.MkdirAll(hooksDir, 0o755); err != nil {
			t.Fatal(err)
		}
		normRegistry, err := NewDefaultRegistry(ws, RegistryOptions{SandboxHelperPath: helper})
		if err != nil {
			t.Fatal(err)
		}
		defer normRegistry.Close()
		_ = normRegistry.SetPermissionMode(PermissionModeFullAccess)
		protArgs, _ := json.Marshal(map[string]string{"command": `if touch .git/hooks/pwn 2>/dev/null; then exit 31; fi; echo "HOOKS_PROTECTED"`})
		protRes := normRegistry.Run(context.Background(), "command", protArgs)
		if protRes.Err != nil || !strings.Contains(protRes.Output, "HOOKS_PROTECTED") {
			t.Fatalf("bwrap protected hooks failed: err=%v output=%q", protRes.Err, protRes.Output)
		}
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPlanModeClampsInheritedPathReadWriteGrantsAndFiltersCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux/macOS read-only Plan shell check")
	}
	var helper string
	if runtime.GOOS == "linux" {
		helper = sandboxHelperForTest(t)
	}
	ws := canonicalTestDir(t)
	sibling := canonicalTestDir(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	if err := os.WriteFile(filepath.Join(sibling, "data.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".pgpass"), []byte("secret-pgpass"), 0o600); err != nil {
		t.Fatal(err)
	}

	var captured publictool.SandboxPolicy
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		captured = request.Sandbox
		return publictool.CommandResult{Output: "ok"}, nil
	})
	registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	ctx := WithPlanMode(context.Background(), true)
	ctx = publictool.WithPlanAuthorization(ctx, publictool.PlanAuthorization{
		Paths: []publictool.PathGrant{
			{Path: ws, Access: publictool.PathReadWrite},
			{Path: sibling, Access: publictool.PathReadWrite},
			{Path: homeDir, Access: publictool.PathReadWrite},
		},
	})
	if res := registry.Run(ctx, "command", json.RawMessage(`{"command":"ls"}`)); res.Err != nil {
		t.Fatalf("Plan command failed: %v", res.Err)
	}

	if !captured.ReadOnlyWorkspace || captured.Network || !captured.IsolateHostRuntime || captured.HomeDir != "" {
		t.Fatalf("Plan sandbox failed to lock down ceiling: %+v", captured)
	}
	hasSiblingRead := false
	for _, g := range captured.Grants {
		if g.Access == publictool.PathReadWrite {
			t.Fatalf("Plan mode leaked PathReadWrite grant %+v", g)
		}
		if g.Path == homeDir {
			t.Fatalf("Plan mode leaked sensitive credential ancestor grant %+v", g)
		}
		if g.Path == sibling && g.Access == publictool.PathRead {
			hasSiblingRead = true
		}
	}
	if !hasSiblingRead {
		t.Fatalf("expected non-credential sibling grant downgraded to PathRead, got grants=%+v", captured.Grants)
	}
	if !slices.Contains(captured.DeniedReadPaths, filepath.Join(homeDir, ".pgpass")) {
		t.Fatalf("expected DeniedReadPaths to include .pgpass, got %v", captured.DeniedReadPaths)
	}

	if runtime.GOOS == "linux" {
		// Real OS sandbox verification: writing into previously granted sibling dir fails in Plan mode.
		realReg, err := NewDefaultRegistry(ws, RegistryOptions{SandboxHelperPath: helper})
		if err != nil {
			t.Fatal(err)
		}
		defer realReg.Close()
		_ = realReg.SetPermissionMode(PermissionModeFullAccess)
		realCtx := WithPlanMode(context.Background(), true)
		realCtx = publictool.WithPlanAuthorization(realCtx, publictool.PlanAuthorization{
			Paths: []publictool.PathGrant{{Path: sibling, Access: publictool.PathReadWrite}},
		})
		cmdArgs, _ := json.Marshal(map[string]string{
			"command": `if touch "` + sibling + `/pwn" 2>/dev/null; then echo "SIBLING_WRITABLE"; exit 9; fi; cat "` + sibling + `/data.txt"`,
		})
		realRes := realReg.Run(realCtx, "command", cmdArgs)
		if realRes.Err != nil || !strings.Contains(realRes.Output, "hello") {
			t.Fatalf("real Plan sandbox did not enforce clamped grant: err=%v output=%q", realRes.Err, realRes.Output)
		}
		if _, statErr := os.Stat(filepath.Join(sibling, "pwn")); !os.IsNotExist(statErr) {
			t.Fatalf("Plan sandbox unexpectedly wrote to sibling grant: %v", statErr)
		}
	}
}

func TestPlanShellProtectsOrFailsClosedWhenWorkspaceContainsCredentials(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux real sandbox integration verification only runs on Linux")
	}
	helper := sandboxHelperForTest(t)
	homeDir := canonicalTestDir(t)
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	pgpass := filepath.Join(homeDir, ".pgpass")
	if err := os.WriteFile(pgpass, []byte("TOP_SECRET_CREDENTIAL_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Using HOME itself as workspace: bwrap must mask .pgpass or Landlock fallback must fail closed.
	registry, err := NewDefaultRegistry(homeDir, RegistryOptions{SandboxHelperPath: helper})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeFullAccess)
	planCtx := WithPlanMode(context.Background(), true)
	res := registry.Run(planCtx, "command", json.RawMessage(`{"command":"cat .pgpass"}`))
	if strings.Contains(res.Output, "TOP_SECRET_CREDENTIAL_VALUE") {
		t.Fatalf("Plan shell leaked .pgpass from HOME workspace! err=%v output=%q", res.Err, res.Output)
	}

	// Workspace equal to or inside a sensitive credential dir (~/.ssh or ~/.ssh/keys) must be refused outright.
	sshSubdir := filepath.Join(homeDir, ".ssh", "keys")
	if err := os.MkdirAll(sshSubdir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sensitiveWS := range []string{filepath.Join(homeDir, ".ssh"), sshSubdir} {
		sensReg, err := NewDefaultRegistry(sensitiveWS, RegistryOptions{SandboxHelperPath: helper})
		if err != nil {
			t.Fatal(err)
		}
		_ = sensReg.SetPermissionMode(PermissionModeFullAccess)
		r := sensReg.Run(planCtx, "command", json.RawMessage(`{"command":"pwd"}`))
		_ = sensReg.Close()
		if r.Err == nil || !strings.Contains(r.Err.Error(), "sensitive credential") {
			t.Fatalf("Plan shell allowed workspace %q inside sensitive dir: err=%v output=%q", sensitiveWS, r.Err, r.Output)
		}
		if standalone := (CommandTool{Workspace: sensitiveWS, Executor: SandboxedCommandExecutor{HelperPath: helper}}).Run(planCtx, json.RawMessage(`{"command":"pwd"}`)); standalone.Err == nil || !strings.Contains(standalone.Err.Error(), "sensitive credential") {
			t.Fatalf("standalone CommandTool allowed workspace %q inside sensitive dir: err=%v", sensitiveWS, standalone.Err)
		}
	}
}

type staticCustomPolicy struct {
	decision publictool.PermissionDecisionKind
	reason   string
	calls    int
	lastEval publictool.PermissionEvaluation
}

func (p *staticCustomPolicy) Authorize(_ context.Context, eval publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	p.calls++
	p.lastEval = eval
	return publictool.PermissionVerdict{Decision: p.decision, Reason: p.reason}, nil
}

func TestCustomPolicyPrecedenceMatrixAndLegacyConfirmationStoreGuard(t *testing.T) {
	ws := canonicalTestDir(t)
	executor := commandExecutorFunc(func(_ context.Context, _ publictool.CommandRequest) (publictool.CommandResult, error) {
		return publictool.CommandResult{Output: "ok"}, nil
	})
	destructArgs := json.RawMessage(`{"command":"psql -c 'DROP DATABASE production'"}`)
	writeArgs := json.RawMessage(`{"path":"note.txt","content":"hi"}`)

	t.Run("customPolicy Deny precedes mandatory confirmation", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeFullAccess)
		policy := &staticCustomPolicy{decision: publictool.PermissionDeny, reason: "blocked by host"}
		registry.SetPermissionPolicy(policy)
		prompts := 0
		registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
			prompts++
			return true
		})
		res := registry.Run(context.Background(), "command", destructArgs)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "blocked by host") {
			t.Fatalf("expected host deny error, got %v", res.Err)
		}
		if policy.calls != 1 || prompts != 0 {
			t.Fatalf("policy calls=%d prompts=%d, want 1/0", policy.calls, prompts)
		}
	})

	t.Run("customPolicy Allow cannot waive Plan write or mandatory confirmation", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeWorkspace)
		policy := &staticCustomPolicy{decision: publictool.PermissionAllow}
		registry.SetPermissionPolicy(policy)
		prompts := 0
		registry.SetPermissionApprovalDecisionHandler(func(_ context.Context, req PermissionRequest) ApprovalDecision {
			prompts++
			if !req.RequireExplicitConfirmation {
				t.Errorf("expected RequireExplicitConfirmation=true")
			}
			return ApprovalAllowOnce
		})

		// Plan write must still be blocked despite custom Allow!
		if res := registry.Run(WithPlanMode(context.Background(), true), "write_file", writeArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "Plan mode") {
			t.Fatalf("custom Allow bypassed Plan mode write block: err=%v", res.Err)
		}
		if policy.lastEval.DefaultDecision != publictool.PermissionDeny {
			t.Fatalf("Plan write DefaultDecision = %q, want deny", policy.lastEval.DefaultDecision)
		}

		// Destructive command still requires human confirmation despite custom Allow!
		if res := registry.Run(context.Background(), "command", destructArgs); res.Err != nil {
			t.Fatalf("confirmed destructive command failed: %v", res.Err)
		}
		if prompts != 1 {
			t.Fatalf("prompts = %d, want 1", prompts)
		}
	})

	t.Run("customPolicy RequireApproval still triggers mandatory confirmation on destructive command", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeAuto)
		registry.SetPermissionPolicy(&staticCustomPolicy{decision: publictool.PermissionRequireApproval})
		prompts := 0
		var sawExplicit bool
		registry.SetPermissionApprovalDecisionHandler(func(_ context.Context, req PermissionRequest) ApprovalDecision {
			prompts++
			sawExplicit = req.RequireExplicitConfirmation
			return ApprovalDeny
		})
		res := registry.Run(context.Background(), "command", destructArgs)
		if res.Err == nil || prompts != 1 || !sawExplicit {
			t.Fatalf("err=%v prompts=%d sawExplicit=%t", res.Err, prompts, sawExplicit)
		}
	})

	t.Run("read-only mode denies destructive command without customPolicy or prompt", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeReadOnly)
		prompts := 0
		registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
			prompts++
			return true
		})
		if res := registry.Run(context.Background(), "command", destructArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "read-only") {
			t.Fatalf("expected read-only deny, got err=%v", res.Err)
		}
		if prompts != 0 {
			t.Fatalf("read-only mode prompted for command: prompts=%d", prompts)
		}
	})

	t.Run("legacy boolean approval handler does not persist explicit confirmation to SessionApprovalStore", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeFullAccess)
		prompts := 0
		registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
			prompts++
			return true
		})
		store := NewSessionApprovalStore(nil)
		ctx := WithSessionApprovalStore(context.Background(), store)
		if res := registry.Run(ctx, "command", destructArgs); res.Err != nil {
			t.Fatalf("first run failed: %v", res.Err)
		}
		if res := registry.Run(ctx, "command", destructArgs); res.Err != nil {
			t.Fatalf("second run failed: %v", res.Err)
		}
		if prompts != 2 || len(store.Snapshot()) != 0 {
			t.Fatalf("prompts=%d storeLen=%d, want 2 prompts and empty session store", prompts, len(store.Snapshot()))
		}
	})

	t.Run("customPolicy Deny on approval resume blocks preapproved execution", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeWorkspace)
		cmdArgs := json.RawMessage(`{"command":"psql -c 'DROP DATABASE production'"}`)
		fp := registry.executionFingerprint(CommandTool{}, PermissionModeWorkspace)
		resumedCtx := WithPreapprovedRequest(context.Background(), PreapprovedRequest{
			Decision:    ApprovalAllowOnce,
			Tool:        "command",
			Arguments:   cmdArgs,
			Fingerprint: fp,
		})
		policy := &staticCustomPolicy{decision: publictool.PermissionDeny, reason: "revoked while waiting"}
		registry.SetPermissionPolicy(policy)
		if res := registry.Run(resumedCtx, "command", cmdArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "revoked while waiting") {
			t.Fatalf("expected host deny on resume, got %v", res.Err)
		}
		if policy.calls != 1 {
			t.Fatalf("policy.calls = %d, want 1", policy.calls)
		}

		// Same check for normal (non-destructive) command preapproved for durable resume.
		normArgs := json.RawMessage(`{"command":"echo ok"}`)
		normResumeCtx := WithPreapprovedRequest(context.Background(), PreapprovedRequest{
			Decision:    ApprovalAllowOnce,
			Tool:        "command",
			Arguments:   normArgs,
			Fingerprint: fp,
		})
		if res := registry.Run(normResumeCtx, "command", normArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "revoked while waiting") {
			t.Fatalf("expected host deny on normal command resume, got %v", res.Err)
		}
	})

	t.Run("Plan mode rejects irreversible destructive commands directly", func(t *testing.T) {
		registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(PermissionModeFullAccess)
		planCtx := WithPlanMode(context.Background(), true)
		prompts := 0
		registry.SetPermissionApprovalHandler(func(context.Context, PermissionRequest) bool {
			prompts++
			return true
		})

		for _, cmd := range []string{`psql -c "DROP DATABASE production"`, `dropdb prod`} {
			args, _ := json.Marshal(map[string]string{"command": cmd})
			if res := registry.Run(planCtx, "command", args); res.Err == nil || !strings.Contains(strings.ToLower(res.Err.Error()), "plan mode") {
				t.Fatalf("Plan mode did not reject destructive command %q: err=%v", cmd, res.Err)
			}
			// Standalone CommandTool defense-in-depth must also reject.
			if res := (CommandTool{Workspace: ws, Executor: executor}).Run(planCtx, args); res.Err == nil {
				t.Fatalf("standalone CommandTool allowed destructive command %q in Plan mode", cmd)
			}
		}

		// customPolicy Allow still cannot waive Plan mode rejection of destructive commands.
		allowPolicy := &staticCustomPolicy{decision: publictool.PermissionAllow}
		registry.SetPermissionPolicy(allowPolicy)
		if res := registry.Run(planCtx, "command", destructArgs); res.Err == nil || !strings.Contains(strings.ToLower(res.Err.Error()), "plan mode") {
			t.Fatalf("customPolicy Allow bypassed Plan destructive denial: err=%v", res.Err)
		}
		if allowPolicy.lastEval.DefaultDecision != publictool.PermissionDeny {
			t.Fatalf("Plan destructive DefaultDecision = %q, want deny", allowPolicy.lastEval.DefaultDecision)
		}

		// customPolicy Deny still takes precedence with host reason.
		registry.SetPermissionPolicy(&staticCustomPolicy{decision: publictool.PermissionDeny, reason: "host policy forbid"})
		if res := registry.Run(planCtx, "command", destructArgs); res.Err == nil || !strings.Contains(res.Err.Error(), "host policy forbid") {
			t.Fatalf("customPolicy Deny did not take precedence in Plan mode: err=%v", res.Err)
		}
		if prompts != 0 {
			t.Fatalf("Plan mode prompted on destructive command: prompts=%d", prompts)
		}
	})
}

func TestCommandAndControlConcurrencySafety(t *testing.T) {
	ws := canonicalTestDir(t)
	executor := commandExecutorFunc(func(_ context.Context, _ publictool.CommandRequest) (publictool.CommandResult, error) {
		return publictool.CommandResult{Output: "ok"}, nil
	})
	registry, err := NewDefaultRegistry(ws, RegistryOptions{CommandExecutor: executor})
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	_ = registry.SetPermissionMode(PermissionModeAuto)

	planCtx := WithPlanMode(context.Background(), true)
	normalCtx := context.Background()

	// Normal mode commands stay exclusive; Plan mode non-background safe commands are parallel-safe.
	if registry.IsConcurrencySafeCall(normalCtx, model.OutputFunctionCall{CallID: "c1", Name: "command", Arguments: `{"command":"git status"}`}) {
		t.Fatal("Normal mode command should be exclusive")
	}
	if !registry.IsConcurrencySafeCall(planCtx, model.OutputFunctionCall{CallID: "c2", Name: "command", Arguments: `{"command":"git status"}`}) {
		t.Fatal("Plan mode non-background command should be concurrency-safe when OS sandbox is active")
	}
	if registry.IsConcurrencySafeCall(planCtx, model.OutputFunctionCall{CallID: "c3", Name: "command", Arguments: `{"command":"sleep 1","background":true}`}) {
		t.Fatal("Plan mode background command must remain exclusive")
	}
	if registry.IsConcurrencySafeCall(planCtx, model.OutputFunctionCall{CallID: "c4", Name: "command", Arguments: `{"command":"psql -c 'DROP DATABASE x'"}`}) {
		t.Fatal("Plan mode destructive command must remain exclusive")
	}
	if registry.IsConcurrencySafeCall(planCtx, model.OutputFunctionCall{CallID: "c5", Name: "command", Arguments: `{"command":"mkfs.ext4 /dev/sdb"}`}) {
		t.Fatal("Plan mode extreme-danger command must remain exclusive")
	}
	if registry.IsConcurrencySafeCall(planCtx, model.OutputFunctionCall{CallID: "c6", Name: "command", Arguments: `{not json`}) {
		t.Fatal("invalid command JSON must remain exclusive")
	}
	if (CommandTool{Workspace: ws, AllowLocalCommand: true}).IsConcurrencySafe(planCtx, json.RawMessage(`{"command":"git status"}`)) {
		t.Fatal("command without active OS sandbox must remain exclusive")
	}

	if !(CommandControlTool{Stop: false}).IsConcurrencySafe(normalCtx, json.RawMessage(`{"command_id":"1"}`)) {
		t.Fatal("command_status should be concurrency-safe")
	}
	if (CommandControlTool{Stop: true}).IsConcurrencySafe(normalCtx, json.RawMessage(`{"command_id":"1"}`)) {
		t.Fatal("command_stop must remain exclusive")
	}
}

var _ = model.ToolPermissionCommand
