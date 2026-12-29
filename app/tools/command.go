package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	commandruntime "github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const (
	commandDescription = "Run a workspace command (64 KB output). Check for partial effects before retrying. With background=true the session tracks the process across turns. Use command_status or command_stop."
	commandFields      = `{"type":"object","properties":{"command":{"type":"string"}`
	commandSchema      = commandFields + commandOptions
	terminalSchema     = commandFields + `,"tty":{"type":"boolean","description":"Foreground only. Task-scoped terminal, read-only workspace, temporary HOME, no network. Use command_input with screen revision. Default 80x24, max 9000 cells."},"rows":{"type":"integer","minimum":2,"maximum":100},"cols":{"type":"integer","minimum":8,"maximum":240}` + commandOptions
	commandOptions     = `,"sandbox_permissions":{"type":"string","enum":["default","network"]},"justification":{"type":"string","description":"Required with sandbox_permissions=network."},"background":{"type":"boolean","description":"Keep the service in the foreground. Do not detach with & or nohup."},"yield_time_ms":{"type":"integer","minimum":0,"maximum":5000,"description":"Initial wait, default 1000."},"timeout_ms":{"type":"integer","minimum":1,"description":"Host-capped. No default for background commands."}},"required":["command"],"additionalProperties":false}`
	maxCommandOutput   = 1 << 20
)

// CommandTool delegates local execution to a kernel-sandboxed executor.
type CommandTool struct {
	Manager               *commandruntime.Manager
	Workspace             string
	workspace             *workspaceIdentity
	StateDir              string
	Timeout               time.Duration
	Executor              publictool.CommandExecutor
	SandboxHelperPath     string
	CommandToolchainPaths []string
	ProtectedPaths        []string
	AllowLocalCommand     bool
	OutputMaxLines        int
	outputMaxLinesRef     *atomic.Int64
	toolchainPaths        func() []string
}

func (t CommandTool) outputLimit() publictool.OutputLimit {
	return publictool.OutputLimit{MaxLines: t.GetOutputMaxLines()}
}

type commandArguments struct {
	TTY                bool   `json:"tty"`
	Rows               int    `json:"rows"`
	Cols               int    `json:"cols"`
	SandboxPermissions string `json:"sandbox_permissions"`
	Justification      string `json:"justification"`
	Command            string `json:"command"`
	Background         bool   `json:"background"`
	Yield              *int64 `json:"yield_time_ms"`
	Timeout            *int64 `json:"timeout_ms"`
}

func (t CommandTool) interactive() bool { return t.Manager.Interactive() && t.sandboxCapability("pty") }

func (t CommandTool) Definition() model.FunctionTool {
	if t.interactive() {
		return functionDefinition("command", commandDescription, terminalSchema)
	}
	return functionDefinition("command", commandDescription+" Non-interactive.", commandSchema)
}

// IsConcurrencySafe allows non-background, non-destructive read-only commands to
// execute concurrently because each runs inside its own read-only, offline OS
// sandbox with an isolated temporary directory.
func (t CommandTool) IsConcurrencySafe(ctx context.Context, raw json.RawMessage) bool {
	if !ReadOnlyShellFromContext(ctx) || !t.supportsReadOnlySandbox() {
		return false
	}
	var args commandArguments
	if err := decodeArguments(raw, &args); err != nil {
		return false
	}
	if args.TTY || args.Background || strings.TrimSpace(args.Command) == "" {
		return false
	}
	if commandPolicy(ctx).ExtremeDangerCommandReason(args.Command) != "" || commandPolicy(ctx).DestructiveConfirmReason(args.Command) != "" {
		return false
	}
	return true
}

func (t CommandTool) Run(ctx context.Context, raw json.RawMessage) Result {
	var args commandArguments
	if err := decodeArguments(raw, &args); err != nil {
		return Result{Err: fmt.Errorf("invalid command arguments: %w", err)}
	}
	if strings.TrimSpace(args.Command) == "" {
		return Result{Err: errors.New("command must not be empty")}
	}
	yield := time.Second
	if args.Yield != nil {
		if *args.Yield < 0 || *args.Yield > 5000 {
			return Result{Err: errors.New("yield_time_ms must be between 0 and 5000")}
		}
		yield = time.Duration(*args.Yield) * time.Millisecond
	}
	timeout := t.Timeout
	if args.Background && args.Timeout == nil {
		// A managed service lives until explicitly stopped or its session ends.
		timeout = 0
	}
	if args.Timeout != nil {
		if *args.Timeout <= 0 || *args.Timeout > int64((time.Duration(1<<63-1))/time.Millisecond) {
			return Result{Err: errors.New("invalid timeout_ms")}
		}
		timeout = time.Duration(*args.Timeout) * time.Millisecond
	}
	workspace := t.Workspace
	if t.workspace != nil {
		resolved, err := t.workspace.resolvedPath()
		if err != nil {
			return Result{Err: err}
		}
		workspace = resolved
	} else {
		var err error
		workspace, err = canonicalWorkspace(workspace)
		if err != nil {
			return Result{Err: err}
		}
	}
	if reason := commandPolicy(ctx).ExtremeDangerCommandReason(args.Command); reason != "" {
		return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: "command matches a blocked dangerous pattern: " + reason}}
	}
	if ReadOnlyShellFromContext(ctx) && commandPolicy(ctx).DestructiveConfirmReason(args.Command) != "" {
		reason := "irreversible destructive commands are not allowed in read-only mode: " + commandPolicy(ctx).DestructiveConfirmReason(args.Command)
		if publictool.NoInteractiveDecisions(ctx) {
			return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: reason}}
		}
		return Result{Err: errors.New(reason)}
	}
	if publictool.NoInteractiveDecisions(ctx) && commandPolicy(ctx).HighRiskCommandReason(args.Command) != "" {
		return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: "high-risk command requires interactive approval"}}
	}
	sandbox, ok := effectiveSandboxPolicyFromContext(ctx)
	if !ok {
		roots, err := t.currentToolchainPaths()
		if err != nil {
			return Result{Err: err}
		}
		sandbox, err = buildEffectiveCommandSandboxPolicy(
			ctx,
			workspace,
			t.StateDir,
			t.ProtectedPaths,
			roots,
			t.supportsReadOnlySandbox(),
		)
		if err != nil {
			return Result{Err: err}
		}
	}
	// A directory can be replaced after approval. Check the approved snapshot,
	// never substitute a new target (or a newer workspace grant) at dispatch.
	if paths := sandbox.CommandToolchainPaths; len(paths) != 0 {
		resolved, err := NormalizeCommandToolchainPaths(paths)
		if err != nil {
			return Result{Err: err}
		}
		if !slices.Equal(resolved, paths) {
			return Result{Err: errors.New("toolchain directory changed after authorization")}
		}
	}
	request := publictool.CommandRequest{Command: args.Command, Workspace: workspace, InvocationID: publictool.InvocationID(ctx), Background: args.Background, Sandbox: sandbox}
	if args.TTY {
		if !t.interactive() || ctx.Value(ttyAuthorization{}) != true || args.Background || args.SandboxPermissions == "network" {
			return Result{Err: errors.New("interactive execution requires an approved isolated foreground terminal")}
		}
		size := publictool.TerminalSize{Rows: args.Rows, Cols: args.Cols}
		if size.Rows == 0 {
			size.Rows = 24
		}
		if size.Cols == 0 {
			size.Cols = 80
		}
		if !size.Valid() {
			return Result{Err: errors.New("invalid terminal size")}
		}
		request.Terminal = &size
	} else if args.Rows != 0 || args.Cols != 0 {
		return Result{Err: errors.New("rows and cols require tty")}
	}
	if t.Manager != nil {
		output, err := t.Manager.Start(ctx, request, timeout, yield)
		if err != nil {
			return Result{Err: err}
		}
		snapshot := output
		modelOutput, truncated, origBytes := publictool.BudgetManagedCommandOutput(ctx, output, t.outputLimit(), true)
		return Result{
			Output:  string(modelOutput),
			Details: &publictool.ExecutionDetails{Command: &snapshot, Truncated: truncated, OriginalBytes: origBytes},
		}
	}
	if args.Background {
		return Result{Err: errors.New("managed background commands require an active Core command manager")}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	executor := t.Executor
	if executor == nil {
		if IsSandboxDisabled(t.AllowLocalCommand) {
			executor = DirectCommandExecutor{}
		} else {
			return publictool.Result{Err: errors.New("command sandbox executor is not configured; inject ext/sandbox/executor or enable AllowLocalCommand")}
		}
	}
	result, err := executor.Execute(commandCtx, request)
	ctxErr := commandCtx.Err()
	status := publictool.TerminalCommandStatus(ctxErr, err, result.ExitCode)
	details := &publictool.ExecutionDetails{Command: &publictool.CommandOutput{Command: publictool.CommandInfo{Command: args.Command, InvocationID: publictool.InvocationID(ctx), Status: status, ExitCode: result.ExitCode}, Output: result.Output, Truncated: result.OutputTruncated}}
	if status == publictool.CommandInterrupted {
		return Result{Details: details, Err: errors.Join(publictool.ErrOutcomeUnknown, err)}
	}
	// An exited process has a complete structured outcome. Keep launch,
	// authorization and capture errors on the tool failure path.
	var exit *exec.ExitError
	var blocker *publictool.ExecutionBlockerError
	if errors.As(err, &blocker) {
		return Result{Err: blocker}
	}
	if ctxErr == nil && result.ExitCode != nil && *result.ExitCode != 0 && errors.As(err, &exit) {
		details.Command.Error = err.Error()
		err = nil
	}
	encoded, truncated, _ := publictool.BudgetManagedCommandOutput(ctx, *details.Command, t.outputLimit(), true)
	modelOutput := string(encoded)
	details.Truncated = truncated
	if truncated {
		details.OriginalBytes = len(result.Output)
	}
	if ctxErr != nil {
		return Result{Details: details, Output: modelOutput, Err: fmt.Errorf("command stopped: %w", ctxErr)}
	}
	if err != nil {
		return Result{Details: details, Output: modelOutput, Err: fmt.Errorf("run sandboxed command: %w", err)}
	}
	return Result{Output: modelOutput, Details: details}
}

func (CommandTool) selfBudgetsOutput() bool { return true }

func (t CommandTool) sandboxCapability(name string) bool {
	reporter, ok := t.Executor.(interface{ Capabilities() []string })
	return ok && slices.Contains(reporter.Capabilities(), name)
}

func (t CommandTool) supportsReadOnlySandbox() bool {
	return runtime.GOOS != "windows" && t.sandboxCapability("sandbox-policy") && !t.sandboxCapability("advisory-read-only")
}

func (t CommandTool) supportsAdvisoryReadOnly() bool {
	return t.sandboxCapability("sandbox-policy") && t.sandboxCapability("advisory-read-only")
}

// limitedBuffer captures command output up to a fixed limit.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	originalLength := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return originalLength, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return originalLength, nil
}

func (b *limitedBuffer) String() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

func commandPolicy(context.Context) commandRiskPolicy { return defaultCommandPolicy{} }

// LookupInvocation can join an existing supervised process or recover a saved
// command page. It never starts a shell or changes the authorization decision.
func (t CommandTool) LookupInvocation(ctx context.Context, raw json.RawMessage) (publictool.InvocationResult, bool, error) {
	if t.Manager == nil {
		return publictool.InvocationResult{}, false, nil
	}
	var args commandArguments
	if err := decodeArguments(raw, &args); err != nil {
		return publictool.InvocationResult{}, false, err
	}
	out, found, err := t.Manager.Recover(ctx, publictool.CallIdentityFromContext(ctx), args.Command)
	if err != nil || !found {
		return publictool.InvocationResult{}, false, err
	}
	if out.Command.Background != args.Background {
		return publictool.InvocationResult{}, false, errors.New("command background mode changed")
	}
	data, _, _ := publictool.BudgetManagedCommandOutput(ctx, out, t.outputLimit(), true)
	return publictool.InvocationResult{Output: string(data), Command: &out.Command}, true, nil
}
