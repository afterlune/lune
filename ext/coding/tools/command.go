package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	profiles "github.com/afterlune/lune/core/permissions"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	commandruntime "github.com/afterlune/lune/ext/coding/commands"
	"github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	commandSchema    = `{"type":"object","properties":{"command":{"type":"string","description":"Non-interactive shell command to run in the workspace"},"sandbox_permissions":{"type":"string","enum":["default","network"],"description":"Default is offline in workspace/auto. Request network only when necessary, never with read-only permissions."},"justification":{"type":"string","description":"Briefly explain why network access is needed."},"background":{"type":"boolean","description":"Keep a requested long-running service alive across task turns. Keep the service in the foreground; do not use shell detachment such as & or nohup. The session owns and can stop it."},"yield_time_ms":{"type":"integer","minimum":0,"maximum":5000,"description":"Initial wait; defaults to 1000 ms. Query command_status if still running."},"timeout_ms":{"type":"integer","minimum":1,"description":"Optional timeout; bounded by the host command limit. Background commands have no default timeout."}},"required":["command"],"additionalProperties":false}`
	maxCommandOutput = 1 << 20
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
	toolchainPathsRef     *[]string
	toolchainMu           *sync.RWMutex
}

func (t CommandTool) outputLimit() outputLimit {
	maxLines := t.OutputMaxLines
	if t.outputMaxLinesRef != nil {
		maxLines = int(t.outputMaxLinesRef.Load())
	}
	if maxLines < 0 {
		maxLines = 0
	}
	return outputLimit{maxLines: maxLines, maxBytes: commandOutputMaxBytes}
}

type commandArguments struct {
	SandboxPermissions string `json:"sandbox_permissions"`
	Justification      string `json:"justification"`
	Command            string `json:"command"`
	Background         bool   `json:"background"`
	Yield              *int64 `json:"yield_time_ms"`
	Timeout            *int64 `json:"timeout_ms"`
}

func (CommandTool) Definition() model.FunctionTool {
	return functionDefinition("command", "Run a non-interactive workspace command. Run directly with default permissions when unsure. On a sandbox denial, check partial effects before changing the command or requesting network. Never automatically replay failed commands. Output is limited to 64 KB with overflow linked. With background=true, the session manages the foreground process beyond this task. Use command_status or command_stop.", commandSchema)
}

// IsConcurrencySafe allows non-background, non-destructive Plan commands to
// execute concurrently because each runs inside its own read-only, offline OS
// sandbox with an isolated temporary directory.
func (t CommandTool) IsConcurrencySafe(ctx context.Context, raw json.RawMessage) bool {
	if !PlanModeFromContext(ctx) || !t.supportsReadOnlySandbox() {
		return false
	}
	var args commandArguments
	if err := decodeArguments(raw, &args); err != nil {
		return false
	}
	if args.Background || strings.TrimSpace(args.Command) == "" {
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
	if t.workspace != nil && t.workspace.root != nil {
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
	authorization := publictool.PlanAuthorizationFromContext(ctx)
	if reason := commandPolicy(ctx).ExtremeDangerCommandReason(args.Command); reason != "" {
		return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: "command matches a blocked dangerous pattern: " + reason}}
	}
	if (PlanModeFromContext(ctx) || publictool.PlanReadOnlyShell(ctx)) && commandPolicy(ctx).DestructiveConfirmReason(args.Command) != "" {
		reason := "irreversible destructive commands are not allowed in Plan mode: " + commandPolicy(ctx).DestructiveConfirmReason(args.Command)
		if publictool.NoInteractiveDecisions(ctx) {
			return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: reason}}
		}
		return Result{Err: errors.New(reason)}
	}
	if publictool.NoInteractiveDecisions(ctx) && commandPolicy(ctx).HighRiskCommandReason(args.Command) != "" && !commandApproved(args.Command, authorization.ApprovedHighRiskCommands) {
		return Result{Err: &publictool.ExecutionBlockerError{Tool: "command", Reason: "high-risk command is not individually approved in the plan"}}
	}
	sandbox, ok := effectiveSandboxPolicyFromContext(ctx)
	if !ok {
		var err error
		sandbox, err = buildEffectiveCommandSandboxPolicy(
			ctx,
			workspace,
			t.StateDir,
			t.ProtectedPaths,
			t.CommandToolchainPaths,
			t.supportsReadOnlySandbox(),
		)
		if err != nil {
			return Result{Err: err}
		}
	}
	request := publictool.CommandRequest{Command: args.Command, Workspace: workspace, InvocationID: publictool.InvocationID(ctx), Background: args.Background, Sandbox: sandbox}
	if t.Manager != nil {
		output, err := t.Manager.Start(ctx, request, timeout, yield)
		if err != nil {
			return Result{Err: err}
		}
		snapshot := output
		modelOutput, truncated, origBytes := budgetManagedCommandOutput(ctx, output, t.outputLimit(), true)
		data, err := json.Marshal(modelOutput)
		return Result{
			Output:  string(data),
			Err:     err,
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
	status := publictool.CommandSucceeded
	if err != nil || result.ExitCode != nil && *result.ExitCode != 0 {
		status = publictool.CommandFailed
	}
	details := &publictool.ExecutionDetails{Command: &publictool.CommandOutput{Command: publictool.CommandInfo{Command: args.Command, InvocationID: publictool.InvocationID(ctx), Status: status, ExitCode: result.ExitCode}, Output: result.Output}}
	modelOutput, truncated := budgetOutput(ctx, result.Output, t.outputLimit(), true)
	details.Truncated = truncated
	if truncated {
		details.OriginalBytes = len(result.Output)
	}
	if commandCtx.Err() != nil {
		return Result{Details: details, Output: modelOutput, Err: fmt.Errorf("command stopped: %w", commandCtx.Err())}
	}
	if err != nil {
		var blocker *publictool.ExecutionBlockerError
		if errors.As(err, &blocker) {
			return Result{Err: blocker}
		}
		return Result{Details: details, Output: modelOutput, Err: fmt.Errorf("run sandboxed command: %w", err)}
	}
	return Result{Output: modelOutput, Details: details}
}

func (CommandTool) selfBudgetsOutput() bool { return true }

func (t CommandTool) supportsReadOnlySandbox() bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if t.Executor != nil {
		switch t.Executor.(type) {
		case DirectCommandExecutor, *DirectCommandExecutor:
			return false
		}
		return true
	}
	return !IsSandboxDisabled(t.AllowLocalCommand)
}

func commandApproved(command string, approved []string) bool {
	normalized := normalizeCommand(command)
	for _, candidate := range approved {
		if normalizeCommand(candidate) == normalized {
			return true
		}
	}
	return false
}

func normalizeCommand(command string) string {
	return strings.Join(strings.Fields(command), " ")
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

func commandPolicy(ctx context.Context) publictool.CommandPolicy {
	if policy := publictool.CommandPolicyFromContext(ctx); policy != nil {
		return policy
	}
	return profiles.Default{}
}
