package tools

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/access"
	"github.com/afterlune/lune/app/extensions/sandbox/executor"
	"github.com/afterlune/lune/app/extensions/sandbox/sandbox"
	"github.com/afterlune/lune/app/internal/commandlog"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func commandText(t *testing.T, raw string) string {
	t.Helper()
	var page publictool.CommandOutput
	if err := json.Unmarshal([]byte(raw), &page); err != nil || page.Command.Status != publictool.CommandSucceeded {
		t.Fatalf("invalid command result %q", raw)
	}
	return page.Output
}

type commandExecutorFunc func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error)

func (f commandExecutorFunc) Execute(ctx context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
	return f(ctx, request)
}

func TestSandboxCommandStreamsOutputAndPreservesExitCode(t *testing.T) {
	helper := sandboxHelperForTest(t)
	command := "printf 'phase-one\\n'; sleep 0.1; printf 'phase-two\\n'; exit 7"
	if runtime.GOOS == "windows" {
		command = "Write-Output phase-one; Start-Sleep -Milliseconds 100; Write-Output phase-two; exit 7"
	}
	var mu sync.Mutex
	var chunks []string
	request := publictool.CommandRequest{Command: command, Workspace: canonicalTestDir(t), OnOutput: func(data []byte) error { mu.Lock(); chunks = append(chunks, string(data)); mu.Unlock(); return nil }}
	request.Sandbox = publictool.SandboxPolicy{PermissionMode: "workspace", Workspace: request.Workspace}
	result, err := (executor.SandboxedCommandExecutor{HelperPath: helper}).Execute(context.Background(), request)
	mu.Lock()
	output := strings.Join(chunks, "")
	mu.Unlock()
	lines := strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n")
	if err == nil || result.ExitCode == nil || *result.ExitCode != 7 || !slices.Contains(lines, "phase-one") || !slices.Contains(lines, "phase-two") {
		t.Fatalf("result=%+v output=%q error=%v", result, output, err)
	}
}

func TestSandboxHelperEOFStopsCommandChildren(t *testing.T) {
	workspace := canonicalTestDir(t)
	helper := sandboxHelperForTest(t)
	command := "(printf started > started; sleep 0.4; printf finished > finished) & wait"
	if runtime.GOOS == "windows" {
		started := strings.ReplaceAll(filepath.Join(workspace, "started"), "'", "''")
		finished := strings.ReplaceAll(filepath.Join(workspace, "finished"), "'", "''")
		command = childMarkerScript(started, finished, 400)
	}
	request := publictool.CommandRequest{Command: command, Workspace: workspace, Sandbox: publictool.SandboxPolicy{PermissionMode: "workspace", Workspace: workspace, TempDir: canonicalTestDir(t)}}
	startupBudget := 3 * time.Second
	if runtime.GOOS == "windows" {
		startupBudget = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), startupBudget+2*time.Second)
	defer cancel()
	process := exec.CommandContext(ctx, helper, "run")
	captured := &commandlog.Buffer{}
	process.Stdout, process.Stderr = captured, captured
	stdin, err := process.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(sandbox.HelperRequest{ProtocolVersion: sandbox.HelperProtocolVersion, CommandRequest: request})
	if _, err := stdin.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(startupBudget)
	for {
		if _, err := os.Stat(filepath.Join(workspace, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = stdin.Close()
			_ = process.Wait()
			text, _ := captured.String()
			t.Fatalf("sandbox child did not start: %s", text)
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = stdin.Close()
	_ = process.Wait()
	if ctx.Err() != nil {
		t.Fatal("helper did not stop after its owner disconnected")
	}
	time.Sleep(450 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(workspace, "finished")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child survived helper EOF: %v", err)
	}
}

func TestSandboxConcurrentCommandsKeepGrants(t *testing.T) {
	helper := sandboxHelperForTest(t)
	workspace := canonicalTestDir(t)
	var wg sync.WaitGroup
	for n := 0; n < 4; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			command := fmt.Sprintf("sleep 0.1; printf complete > marker-%d", n)
			if runtime.GOOS == "windows" {
				command = fmt.Sprintf("Start-Sleep -Milliseconds 100; Set-Content -LiteralPath marker-%d complete", n)
			}
			request := publictool.CommandRequest{Command: command, Workspace: workspace, Sandbox: publictool.SandboxPolicy{PermissionMode: "workspace", Workspace: workspace}}
			result, err := (executor.SandboxedCommandExecutor{HelperPath: helper}).Execute(context.Background(), request)
			if err != nil || result.ExitCode == nil || *result.ExitCode != 0 {
				t.Errorf("command %d: result=%+v error=%v", n, result, err)
			}
		}(n)
	}
	wg.Wait()
	for n := 0; n < 4; n++ {
		data, err := os.ReadFile(filepath.Join(workspace, fmt.Sprintf("marker-%d", n)))
		if err != nil || !strings.Contains(string(data), "complete") {
			t.Fatalf("command %d marker=%q error=%v", n, data, err)
		}
	}
}

func TestSandboxHelperRejectsOldProtocol(t *testing.T) {
	helper := sandboxHelperForTest(t)
	process := exec.Command(helper, "run")
	process.Stdin = strings.NewReader(`{"Command":"echo must-not-run","Workspace":"."}` + "\n")
	output, err := process.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "unsupported sandbox helper protocol") {
		t.Fatalf("old protocol output=%q error=%v", output, err)
	}
}

func TestCommandToolDelegatesToHostExecutorWithStableInvocationID(t *testing.T) {
	workspace := canonicalTestDir(t)
	var received publictool.CommandRequest
	executor := commandExecutorFunc(func(ctx context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		received = request
		if got := publictool.InvocationID(ctx); got != "tool_stable" {
			t.Errorf("context invocation ID = %q", got)
		}
		return publictool.CommandResult{Output: "sandbox result", ExitCode: new(0)}, nil
	})
	arguments := json.RawMessage(`{"command":"echo test"}`)
	ctx := publictool.WithInvocationID(context.Background(), "tool_stable")
	result := (CommandTool{Workspace: workspace, Executor: executor}).Run(ctx, arguments)
	if result.Err != nil || commandText(t, result.Output) != "sandbox result" {
		t.Fatalf("CommandTool result = %#v", result)
	}
	if received.Command != "echo test" || received.Workspace != workspace || received.InvocationID != "tool_stable" {
		t.Fatalf("host command request = %#v", received)
	}
}

func TestCommandToolRejectsUnmanagedBackgroundExecution(t *testing.T) {
	calls := 0
	tool := CommandTool{Workspace: canonicalTestDir(t), Executor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
		calls++
		return publictool.CommandResult{}, nil
	})}
	result := tool.Run(context.Background(), json.RawMessage(`{"command":"server","background":true}`))
	if result.Err == nil || !strings.Contains(result.Err.Error(), "managed background commands require") {
		t.Fatalf("background result = %#v, want managed-runtime error", result)
	}
	if calls != 0 {
		t.Fatalf("unmanaged executor ran %d commands", calls)
	}
}

func TestCommandToolFailsClosedWithoutSandboxHelper(t *testing.T) {
	missing := filepath.Join(canonicalTestDir(t), "missing-helper")
	result := (CommandTool{Workspace: canonicalTestDir(t), Executor: executor.SandboxedCommandExecutor{HelperPath: missing}, SandboxHelperPath: missing}).Run(context.Background(), json.RawMessage(`{"command":"echo test"}`))
	if result.Err == nil || !strings.Contains(result.Err.Error(), "sandbox helper") {
		t.Fatalf("command result = %#v, want missing sandbox helper error", result)
	}
}

func TestCommandToolHasNoHostToolchainGrantByDefault(t *testing.T) {
	var received publictool.CommandRequest
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		received = request
		return publictool.CommandResult{Output: "ok", ExitCode: new(0)}, nil
	})
	result := (CommandTool{Workspace: canonicalTestDir(t), Executor: executor}).Run(context.Background(), json.RawMessage(`{"command":"echo ok"}`))
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	if len(received.Sandbox.Grants) != 0 || len(received.Sandbox.CommandToolchainPaths) != 0 {
		t.Fatalf("default command grants = %#v, toolchain paths = %#v", received.Sandbox.Grants, received.Sandbox.CommandToolchainPaths)
	}
}

func TestCommandToolPassesApprovedPathGrantsToSandboxExecutor(t *testing.T) {
	workspace := canonicalTestDir(t)
	extraPath := canonicalTestDir(t)
	toolchainPath := canonicalTestDir(t)
	var received publictool.CommandRequest
	executor := commandExecutorFunc(func(_ context.Context, request publictool.CommandRequest) (publictool.CommandResult, error) {
		received = request
		return publictool.CommandResult{Output: "ok", ExitCode: new(0)}, nil
	})
	grant := publictool.PathGrant{Path: extraPath, Access: publictool.PathRead}
	ctx := publictool.WithApprovedPathGrant(context.Background(), grant)
	commandTool := CommandTool{Workspace: workspace, Executor: executor, CommandToolchainPaths: []string{toolchainPath}}
	result := commandTool.Run(ctx, json.RawMessage(`{"command":"echo ok"}`))
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	if received.Sandbox.PermissionMode != string(PermissionModeWorkspace) || received.Sandbox.Workspace != workspace || received.Sandbox.Network {
		t.Fatalf("sandbox policy = %#v", received.Sandbox)
	}
	if len(received.Sandbox.Grants) != 2 || received.Sandbox.Grants[0] != grant || received.Sandbox.Grants[1] != (publictool.PathGrant{Path: toolchainPath, Access: publictool.PathRead}) {
		t.Fatalf("sandbox grants = %#v", received.Sandbox.Grants)
	}
	if len(received.Sandbox.CommandToolchainPaths) != 1 || received.Sandbox.CommandToolchainPaths[0] != toolchainPath {
		t.Fatalf("sandbox toolchain paths = %#v", received.Sandbox.CommandToolchainPaths)
	}
	fullAccess := WithPermissionMode(context.Background(), string(PermissionModeFullAccess))
	result = commandTool.Run(fullAccess, json.RawMessage(`{"command":"echo ok"}`))
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	if received.Sandbox.PermissionMode != string(PermissionModeFullAccess) || received.Sandbox.HomeDir == "" || !received.Sandbox.Network {
		t.Fatalf("full-access sandbox policy = %#v", received.Sandbox)
	}
}

func TestToolchainRootRejectedBeforeActivation(t *testing.T) {
	ws := canonicalTestDir(t)
	root := filepath.VolumeName(ws) + string(filepath.Separator)
	if _, err := NormalizeCommandToolchainPaths([]string{root}); err == nil {
		t.Fatal("accepted filesystem root as a toolchain")
	}
	valid := canonicalTestDir(t)
	set, err := NewToolset(ToolsetOptions{Workspace: ws, CommandToolchainPaths: []string{valid}})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(t.Context())
	if err := set.SetCommandToolchainPaths([]string{root}); err == nil {
		t.Fatal("activated filesystem root")
	}
	if got := set.CommandToolchainPaths(); len(got) != 1 || got[0] != valid {
		t.Fatalf("changed previous grants: %v", got)
	}
	cmd := CommandTool{Workspace: ws, CommandToolchainPaths: []string{root},
		Executor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
			t.Fatal("dispatched command with invalid grants")
			return publictool.CommandResult{}, nil
		})}
	if result := cmd.Run(t.Context(), json.RawMessage(`{"command":"echo ok"}`)); result.Err == nil {
		t.Fatal("direct command accepted filesystem root")
	}
}

func TestToolchainRootReplacedAfterActivation(t *testing.T) {
	dir := filepath.Join(canonicalTestDir(t), "toolchain")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dispatched := false
	set, err := NewToolset(ToolsetOptions{Workspace: canonicalTestDir(t), CommandToolchainPaths: []string{dir},
		CommandExecutor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
			dispatched = true
			return publictool.CommandResult{ExitCode: new(0)}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	defer set.Close(t.Context())
	args := json.RawMessage(`{"command":"echo ok"}`)
	approved, err := set.tools["command"].(CommandTool).FinalizeAuthorization(t.Context(), args, publictool.AuthorizationPrep{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{filepath.VolumeName(dir) + string(filepath.Separator), canonicalTestDir(t)} {
		if err := os.Symlink(target, dir); err != nil {
			if runtime.GOOS == "windows" {
				t.Skip(err)
			}
			t.Fatal(err)
		}
		for _, ctx := range []context.Context{t.Context(), approved} {
			if r := set.Run(ctx, "command", args); r.Err == nil || dispatched {
				t.Fatalf("replacement %q reached executor=%v, err=%v", target, dispatched, r.Err)
			}
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadOnlyShellNarrowsFullAccessGrants(t *testing.T) {
	ctx := WithPermissionMode(t.Context(), string(PermissionModeFullAccess))
	grant := publictool.PathGrant{Path: canonicalTestDir(t), Access: publictool.PathReadWrite}
	ctx = publictool.WithApprovedPathGrant(WithReadOnlyShell(ctx, true), grant)
	policy, err := buildEffectiveCommandSandboxPolicy(ctx, canonicalTestDir(t), "", nil, nil, true)
	if runtime.GOOS == "windows" {
		if err == nil {
			t.Fatal("accepted unsupported read-only sandbox")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	grant.Access = publictool.PathRead
	if !policy.ReadOnlyWorkspace || !policy.IsolateHostRuntime || policy.Network || policy.HomeDir != "" ||
		policy.PermissionMode != "workspace" || len(policy.Grants) != 1 || policy.Grants[0] != grant {
		t.Fatalf("read-only shell widened authority: %+v", policy)
	}
}

func TestHighRiskAndOpaqueCommandsRequireInteractiveExecution(t *testing.T) {
	commands := []string{
		"rm -rf ./build",
		"find . -delete",
		"rsync --delete source/ target/",
		"erase /s /q .\\*",
		"ErAsE /q /S *.log",
		`cmd.exe /c erase /s /q .\*`,
		`C:\Windows\System32\cmd.exe /k "erase /s /q .\*"`,
		"python -c \"import os; os.remove('data')\"",
		"bash -c 'echo opaque'",
	}
	for _, command := range commands {
		t.Run(command, func(t *testing.T) {
			workspace := canonicalTestDir(t)
			calls := 0
			executor := commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
				calls++
				return publictool.CommandResult{Output: "ran", ExitCode: new(0)}, nil
			})
			tool := CommandTool{Workspace: workspace, Executor: executor}
			arguments, err := json.Marshal(struct {
				Command string `json:"command"`
			}{Command: command})
			if err != nil {
				t.Fatal(err)
			}
			nonInteractive := publictool.WithNoInteractiveDecisions(context.Background(), true)
			result := tool.Run(nonInteractive, arguments)
			var blocker *publictool.ExecutionBlockerError
			if !errors.As(result.Err, &blocker) {
				t.Fatalf("unapproved command error = %v, want an execution blocker", result.Err)
			}
			if calls != 0 {
				t.Fatalf("unapproved command reached executor %d times", calls)
			}

			ctx := publictool.WithNoInteractiveDecisions(WithPermissionMode(context.Background(), string(PermissionModeFullAccess)), false)
			result = tool.Run(ctx, arguments)
			if result.Err != nil || calls != 1 {
				t.Fatalf("approved command result = %#v, executor calls = %d", result, calls)
			}

			fullAccessCtx := WithPermissionMode(context.Background(), string(PermissionModeFullAccess))
			result = tool.Run(fullAccessCtx, arguments)
			if result.Err != nil || calls != 2 {
				t.Fatalf("full-access command result = %#v, executor calls = %d", result, calls)
			}
		})
	}
}

func TestKnownExtremeDangerCommandSpellingsAreBlocked(t *testing.T) {
	commands := []string{
		"mkfs.ext4 /dev/sdb", "diskpart clean", "Set-MpPreference -DisableRealtimeMonitoring $true",
		"iptables -F", `bcdedit /delete {current}`, "dd if=/dev/zero of=/dev/sdb", "format C:",
		"efibootmgr -B", "systemctl disable firewalld", "sudo id", "su -", "rm -rf /", "rm -rf /etc", `Remove-Item -Recurse C:\Windows`,
	}
	for _, command := range commands {
		t.Run(command, func(t *testing.T) {
			calls := 0
			tool := CommandTool{Workspace: canonicalTestDir(t), Executor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
				calls++
				return publictool.CommandResult{Output: "ran", ExitCode: new(0)}, nil
			})}
			arguments, _ := json.Marshal(struct {
				Command string `json:"command"`
			}{Command: command})
			contexts := map[string]context.Context{
				"ordinary":        context.Background(),
				"full-access":     WithPermissionMode(context.Background(), string(PermissionModeFullAccess)),
				"non-interactive": publictool.WithNoInteractiveDecisions(context.Background(), true),
			}
			for name, ctx := range contexts {
				if result := tool.Run(ctx, arguments); result.Err == nil {
					t.Errorf("%s mode allowed extreme command", name)
				}
			}
			if calls != 0 {
				t.Fatalf("extreme command reached executor %d times", calls)
			}
		})
	}
}

func sandboxHelperForTest(t *testing.T) string {
	t.Helper()
	if helper := os.Getenv("LUNE_SANDBOX_TEST_HELPER"); helper != "" {
		return helper
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatalf("locate command test working directory: %v", err)
	}
	moduleRoot := ""
	for directory := filepath.Clean(workingDirectory); ; directory = filepath.Dir(directory) {
		if _, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil {
			moduleRoot = directory
			break
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
	}
	if moduleRoot == "" {
		t.Fatalf("could not find luneCore go.mod above %q", workingDirectory)
	}
	sandboxRoot := filepath.Join(moduleRoot, "extensions", "sandbox")
	name := "lune-sandbox"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(canonicalTestDir(t), name)
	command := exec.Command("go", "build", "-trimpath", "-o", path, "./cmd/lune-sandbox")
	command.Dir = sandboxRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build sandbox helper: %v\n%s", err, output)
	}
	return path
}

// Use a real child process without PowerShell background jobs, which depend
// on remoting infrastructure beyond the sandbox's process-tree contract.
func childMarkerScript(started, finished string, delayMS int) string {
	script := fmt.Sprintf("[System.IO.File]::WriteAllText('%s','started'); [System.Threading.Thread]::Sleep(%d); [System.IO.File]::WriteAllText('%s','finished')", started, delayMS, finished)
	var encoded []byte
	for _, unit := range utf16.Encode([]rune(script)) {
		encoded = binary.LittleEndian.AppendUint16(encoded, unit)
	}
	return "& ($PSHOME + '\\powershell.exe') -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(encoded)
}

func TestCommandToolOutputLineLimitDefaultAndDynamicReload(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	workspace := canonicalTestDir(t)

	shortLines := "first\n" + strings.Repeat("x\n", 2148) + "last\n"
	over64KB := strings.Repeat("0123456789abcdef\n", 5000)
	currentOutput := shortLines

	executor := commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
		code := 0
		return publictool.CommandResult{Output: currentOutput, ExitCode: &code}, nil
	})
	registry, err := NewDefaultRegistry(workspace, RegistryOptions{
		CommandExecutor:       executor,
		CommandOutputMaxLines: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registry.Close() })
	if err := registry.SetPermissionMode(PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}

	args := json.RawMessage(`{"command":"echo test"}`)

	// More than 2000 short lines fit, including the JSON escaping.
	res := registry.Run(context.Background(), "command", args)
	if res.Err != nil || commandText(t, res.Output) != shortLines {
		t.Fatalf("default unlimited lines failed: err=%v len=%d", res.Err, len(res.Output))
	}

	// Unmanaged commands provide the full stream in a separate file.
	currentOutput = over64KB
	res = registry.Run(context.Background(), "command", args)
	if res.Err != nil || !strings.Contains(res.Output, "Full output:") || len(res.Output) > 8<<10 {
		t.Fatalf("expected 8 KiB preview: err=%v len=%d", res.Err, len(res.Output))
	}

	currentOutput = shortLines
	for _, lines := range []int{50, 20} {
		registry.SetCommandOutputMaxLines(lines)
		if got := registry.CommandOutputMaxLines(); got != lines {
			t.Fatalf("CommandOutputMaxLines = %d, want %d", got, lines)
		}
		res = registry.Run(context.Background(), "command", args)
		text := commandText(t, res.Output)
		if res.Err != nil || !strings.HasPrefix(text, "first\n") || !strings.HasSuffix(text, "last\n") ||
			strings.Count(text, "x\n") != lines-2 || !strings.Contains(text, "Full output:") {
			t.Fatalf("expected %d source lines from both ends, got %q", lines, text)
		}
	}

	registry.SetCommandOutputMaxLines(0)
	res = registry.Run(context.Background(), "command", args)
	if res.Err != nil || commandText(t, res.Output) != shortLines {
		t.Fatalf("reset to unlimited lines failed: err=%v len=%d", res.Err, len(res.Output))
	}
}

func TestDirectCommandObservation(t *testing.T) {
	cmd := CommandTool{Workspace: canonicalTestDir(t), Executor: DirectCommandExecutor{}}
	for _, code := range []int{0, 7} {
		r := cmd.Run(t.Context(), json.RawMessage(fmt.Sprintf(`{"command":"exit %d"}`, code)))
		var page publictool.CommandOutput
		if r.Err != nil || json.Unmarshal([]byte(r.Output), &page) != nil || page.Command.ExitCode == nil || *page.Command.ExitCode != code || page.Output != "" || (page.Command.Status == publictool.CommandFailed) != (code != 0) {
			t.Fatalf("exit %d: %q, %v", code, r.Output, r.Err)
		}
	}
}

func TestDirectCommandMissingExit(t *testing.T) {
	cmd := CommandTool{Workspace: canonicalTestDir(t), Executor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
		return publictool.CommandResult{Output: "unconfirmed"}, nil
	})}
	res := cmd.Run(t.Context(), json.RawMessage(`{"command":"probe"}`))
	if !errors.Is(res.Err, publictool.ErrOutcomeUnknown) || res.Details.Command.Command.Status != publictool.CommandInterrupted {
		t.Fatal("missing exit treated as settled", res.Err)
	}
}

func TestStandaloneCommandFailureBudget(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	for _, cause := range []string{"capture failure", strings.Repeat("capture failure ", 500)} {
		set, defaults, err := Default(ToolsetOptions{Workspace: canonicalTestDir(t), CommandExecutor: commandExecutorFunc(func(context.Context, publictool.CommandRequest) (publictool.CommandResult, error) {
			return publictool.CommandResult{Output: "first" + strings.Repeat("x", 12000) + "last", OutputTruncated: true}, errors.New(cause)
		})})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = set.Close(context.Background()) })
		var feedback string
		model := lune.ModelFunc(func(_ context.Context, req lune.Request) (lune.Turn, error) {
			if len(req.Context) == 1 {
				return lune.Turn{Calls: []lune.Call{{ID: "call", Name: "command", Input: `{"command":"check"}`}}}, nil
			}
			feedback = req.Context[len(req.Context)-1].Output.Display()
			return lune.Turn{Text: "done"}, nil
		})
		session, err := lune.NewSession(lune.Config{Model: model, Defaults: defaults, Authorize: access.FullAccess.Authorize})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = session.Run(t.Context(), "check"); err != nil {
			t.Fatal(err)
		}
		if len(feedback) > commandlog.PreviewLimit || !strings.Contains(feedback, "first") || !strings.Contains(feedback, "last") ||
			!strings.Contains(feedback, "capture failure") || !strings.Contains(feedback, "Retained output:") || strings.Contains(feedback, `... omitted ... Full output:`) {
			t.Fatalf("standalone feedback is missing evidence or too long: %d bytes, %.120s", len(feedback), feedback)
		}
	}
}
