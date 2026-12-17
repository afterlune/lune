package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

// Run executes a named tool with its JSON arguments.
func (r *Registry) Run(ctx context.Context, name string, arguments json.RawMessage) Result {
	ctx = r.contextWithPermissionMode(ctx, name)
	registeredTool, ctx, err := r.authorizedTool(ctx, name, arguments)
	if err != nil {
		return Result{Err: err}
	}
	metadata, _ := r.ToolMetadata(name)
	return r.runWithInterceptors(ctx, registeredTool, callIDFromContext(ctx), name, arguments, metadata)
}

// executionFingerprint binds a session approval to the workspace, permission mode,
// shell, toolchains, and sandbox state that produced it.
func (r *Registry) executionFingerprint(registeredTool Tool, mode PermissionMode) string {
	workspace := ""
	if r.workspaceRoot != nil && r.workspaceRoot.root != nil {
		workspace = r.workspaceRoot.root.Name()
	}
	var toolchains []string
	if commandTool, ok := registeredTool.(CommandTool); ok {
		toolchains = commandTool.CommandToolchainPaths
	}
	fingerprint := ComputeExecutionFingerprint(workspace, string(mode), executionShell(), toolchains, IsSandboxDisabled(r.allowLocalCommands))
	if identified, ok := registeredTool.(interface{ ExecutionFingerprint() string }); ok {
		if implementation := identified.ExecutionFingerprint(); implementation != "" {
			fingerprint += ";implementation=" + implementation
		}
	}
	return fingerprint + ";provider=" + r.permissions.provider.Fingerprint()
}

// executionShell names the shell commands run under, mirroring directExecutor.
func executionShell() string {
	if runtime.GOOS == "windows" {
		return "cmd.exe"
	}
	return "/bin/sh"
}

type preparedToolAuth struct {
	name              string
	tool              Tool
	metadata          model.ToolMetadata
	permissions       *permissionSettings
	ctx               context.Context
	request           PermissionRequest
	pathGrant         *publictool.PathGrant
	arguments         json.RawMessage
	commandBackground bool
}

func (r *Registry) prepareToolAuthorization(ctx context.Context, name string, arguments json.RawMessage) (preparedToolAuth, error) {
	if r == nil {
		return preparedToolAuth{}, errors.New("tool registry is nil")
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[name]
	metadata := r.toolMetadata[name]
	permissions := r.permissions
	fallbackTool := r.mcpDefaults[name].tool
	nativeControl, _ := fallbackTool.(CommandControlTool)
	pathPolicy, _ := registeredTool.(PathAccessTool)
	if builtInPolicy, ok := fallbackTool.(PathAccessTool); ok {
		pathPolicy = builtInPolicy
	}
	r.mu.RUnlock()
	if ctx.Value(streamReadKey{}) == true && !validStreamRead(registeredTool, metadata, arguments) {
		return preparedToolAuth{}, ErrDeferStreamRead
	}
	if !exists {
		return preparedToolAuth{}, errors.New("unknown tool: " + name)
	}
	profileName := permissionModeFromRegistry(ctx, permissions, metadata)
	profile, ok := permissions.provider.Resolve(string(profileName))
	if !ok {
		return preparedToolAuth{}, fmt.Errorf("unknown permission profile %q", profileName)
	}
	mode := executionMode(profile)
	ctx = WithPermissionMode(ctx, string(mode))
	if mode == PermissionModeReadOnly {
		ctx = WithPlanMode(ctx, true)
	}
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return preparedToolAuth{}, fmt.Errorf("tool %q is currently unavailable", name)
	}
	// Command IDs issued by the built-in backend remain usable after an MCP
	// override reconnects. Check ownership before selecting the original backend.
	if _, native := registeredTool.(CommandControlTool); !native && nativeControl.Manager != nil &&
		nativeControl.authorizeCommand(ctx, arguments) == nil {
		registeredTool = nativeControl
	}
	var (
		commandRequest    commandArguments
		destructiveReason string
		commandBackground bool
	)
	if metadata.PermissionClass == model.ToolPermissionCommand {
		_, builtin := registeredTool.(CommandTool)
		if builtin {
			if err := decodeArguments(arguments, &commandRequest); err != nil {
				return preparedToolAuth{}, fmt.Errorf("invalid command arguments: %w", err)
			}
		}
		if builtin || json.Unmarshal(arguments, &commandRequest) == nil {
			commandBackground = commandRequest.Background
			if commandRequest.Command != "" {
				if reason := extremeDangerCommandReason(commandRequest.Command); reason != "" {
					return preparedToolAuth{}, &publictool.ExecutionBlockerError{Tool: name, Reason: "command matches a blocked dangerous pattern: " + reason}
				}
				destructiveReason = destructiveConfirmReason(commandRequest.Command)
			}
		}
	}
	if control, ok := registeredTool.(CommandControlTool); ok {
		if err := control.authorizeCommand(ctx, arguments); err != nil {
			return preparedToolAuth{}, err
		}
	}
	var pathGrant *publictool.PathGrant
	if pathPolicy != nil {
		grant, err := pathPolicy.PathAccessRequest(ctx, arguments)
		if err != nil {
			return preparedToolAuth{}, err
		}
		pathGrant = grant
		if err := r.checkFileToolBoundary(ctx, arguments, metadata); err != nil {
			return preparedToolAuth{}, err
		}
	}
	var planSandboxUnavailableReason string
	if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionCommand {
		if _, isControl := registeredTool.(CommandControlTool); !isControl {
			cmdTool, isCmdTool := registeredTool.(CommandTool)
			if !isCmdTool || !cmdTool.supportsReadOnlySandbox() {
				planSandboxUnavailableReason = fmt.Sprintf("tool %q requires an active OS read-only, network-isolated sandbox in Plan mode", name)
			} else {
				ctx = publictool.WithPlanReadOnlyShell(ctx, true)
			}
		}
	}
	fingerprint := r.executionFingerprint(registeredTool, profileName)
	permissionRequest := PermissionRequest{profileName: string(profileName),
		Tool: name, AgentID: model.AgentIDFromContext(ctx), Arguments: append(json.RawMessage(nil), arguments...), Metadata: metadata,
		PathGrant:                    pathGrant,
		Fingerprint:                  fingerprint,
		RequireExplicitConfirmation:  destructiveReason != "",
		PlanSandboxUnavailableReason: planSandboxUnavailableReason,
	}
	// Only native readers enforce credential pruning. Keep third-party grants
	// and cross-session output access behind the existing approval boundary.
	switch registeredTool.(type) {
	case ReadFileTool, ReadImageTool, ListDirTool, GlobTool, GrepTool:
		if pathGrant != nil && pathGrant.Access == publictool.PathRead {
			raw, err := extractTargetPathArgument(arguments)
			spill := canonicalizeExistingOrMissing(toolOutputDir())
			permissionRequest.ordinaryHostRead = err == nil && spill != "" &&
				!pathWithin("/proc", pathGrant.Path) && !pathWithin("/sys", pathGrant.Path) && !pathWithin("/dev", pathGrant.Path) &&
				!pathWithin(filepath.Clean(toolOutputDir()), filepath.Clean(raw)) &&
				!pathWithin(spill, pathGrant.Path) && !pathWithin(pathGrant.Path, spill)
		}
	}
	if cmd, ok := registeredTool.(CommandTool); ok && metadata.PermissionClass == model.ToolPermissionCommand {
		switch commandRequest.SandboxPermissions {
		case "", "default":
		case "network":
			if PlanModeFromContext(ctx) || publictool.PlanReadOnlyShell(ctx) || mode == PermissionModeReadOnly {
				return preparedToolAuth{}, &publictool.ExecutionBlockerError{Tool: name, Reason: "sandbox_denied: network is unavailable in Plan or read-only mode"}
			}
			if strings.TrimSpace(commandRequest.Justification) == "" {
				return preparedToolAuth{}, errors.New("network access requires justification")
			}
			permissionRequest.networkCommand = true
			permissionRequest.Fingerprint += ";network=requested"
		default:
			return preparedToolAuth{}, errors.New("unknown sandbox_permissions")
		}
		switch cmd.Executor.(type) {
		case DirectCommandExecutor, *DirectCommandExecutor:
			if mode != PermissionModeFullAccess {
				return preparedToolAuth{}, errors.New("restricted commands require an OS sandbox")
			}
		case nil, SandboxedCommandExecutor, *SandboxedCommandExecutor:
			if cmd.Executor == nil && IsSandboxDisabled(cmd.AllowLocalCommand) && mode != PermissionModeFullAccess {
				return preparedToolAuth{}, errors.New("restricted commands require an OS sandbox")
			}
			permissionRequest.offlineCommand = !permissionRequest.networkCommand && (mode == PermissionModeWorkspace || mode == PermissionModeAuto)
		}
	}
	if destructiveReason != "" {
		if mode == PermissionModeReadOnly {
			permissionRequest.AutoReviewReason = "Irreversible destructive commands are not allowed in read-only mode: " + destructiveReason
		} else if PlanModeFromContext(ctx) {
			permissionRequest.AutoReviewReason = "Irreversible destructive commands are not allowed in Plan mode: " + destructiveReason
		} else {
			permissionRequest.AutoReviewReason = "Irreversible destructive operation requires explicit confirmation: " + destructiveReason
		}
	}
	return preparedToolAuth{
		name:              name,
		tool:              registeredTool,
		metadata:          metadata,
		permissions:       permissions,
		ctx:               ctx,
		request:           permissionRequest,
		pathGrant:         pathGrant,
		arguments:         arguments,
		commandBackground: commandBackground,
	}, nil
}

func (r *Registry) finalizeAuthorizedContext(p preparedToolAuth) (context.Context, error) {
	ctx := p.ctx
	if cmdTool, isCmdTool := p.tool.(CommandTool); isCmdTool {
		if PlanModeFromContext(ctx) {
			ctx = publictool.WithPlanReadOnlyShell(ctx, true)
		}
		workspace := cmdTool.Workspace
		if cmdTool.workspace != nil && cmdTool.workspace.root != nil {
			if resolved, err := cmdTool.workspace.resolvedPath(); err == nil {
				workspace = resolved
			}
		} else if resolved, err := canonicalWorkspace(workspace); err == nil {
			workspace = resolved
		}
		policy, err := buildEffectiveCommandSandboxPolicy(
			ctx,
			workspace,
			firstNonEmptyString(cmdTool.StateDir, r.stateDir),
			cmdTool.ProtectedPaths,
			cmdTool.CommandToolchainPaths,
			cmdTool.supportsReadOnlySandbox(),
		)
		if err != nil {
			if publictool.NoInteractiveDecisions(ctx) {
				return ctx, &publictool.ExecutionBlockerError{Tool: p.name, Reason: err.Error()}
			}
			return ctx, err
		}
		if p.request.networkCommand && !policy.ReadOnlyWorkspace {
			policy.Network = true
		}
		ctx = withEffectiveSandboxPolicy(ctx, policy)
	}
	if p.pathGrant != nil {
		ctx = WithApprovedPathGrant(ctx, *p.pathGrant)
	}
	if p.metadata.PermissionClass == model.ToolPermissionCommand && publictool.NoInteractiveDecisions(ctx) {
		var request struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(p.arguments, &request) == nil && request.Command != "" {
			if highRiskCommandReason(request.Command) != "" && !commandApproved(request.Command, publictool.PlanAuthorizationFromContext(ctx).ApprovedHighRiskCommands) {
				return ctx, &publictool.ExecutionBlockerError{Tool: p.name, Reason: "high-risk command is not individually approved in the plan"}
			}
		}
	}
	return ctx, nil
}

// StreamReadContext marks speculative reads so authorization rechecks the
// actual implementation and scope even if the registry changed during streaming.
type streamReadKey struct{}

func StreamReadContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, streamReadKey{}, true)
}

var ErrDeferStreamRead = errors.New("defer read to tool node")

func validStreamRead(t Tool, m model.ToolMetadata, args json.RawMessage) bool {
	if m.PermissionClass != model.ToolPermissionWorkspaceRead || !m.ReadOnly {
		return false
	}
	switch t.(type) {
	case ReadFileTool:
		_, _, _, err := parseReadFileArgs(args)
		return err == nil
	case ReadImageTool:
		_, err := parseReadImageArgs(args)
		return err == nil
	case ListDirTool:
		_, _, err := parseListDirArgs(args)
		return err == nil
	case GlobTool:
		_, _, _, err := parseGlobArgs(args)
		return err == nil
	case GrepTool:
		_, _, _, err := parseGrepArgs(args)
		return err == nil
	default:
		return false
	}
}

func (r *Registry) streamReadAllowed(ctx context.Context, p preparedToolAuth) bool {
	if p.pathGrant != nil {
		return false
	}
	r.mu.RLock()
	clean := len(r.interceptors) == 0
	r.mu.RUnlock()
	return clean && p.permissions.evaluateStatic(ctx, p.request).outcome == permissionStaticAllow
}

func (r *Registry) authorizedTool(ctx context.Context, name string, arguments json.RawMessage) (Tool, context.Context, error) {
	prepared, err := r.prepareToolAuthorization(ctx, name, arguments)
	if err != nil {
		return nil, ctx, err
	}
	if ctx.Value(streamReadKey{}) == true && !r.streamReadAllowed(prepared.ctx, prepared) {
		return nil, ctx, ErrDeferStreamRead
	}
	if err := prepared.permissions.authorize(prepared.ctx, prepared.request); err != nil {
		return nil, prepared.ctx, err
	}
	finalCtx, err := r.finalizeAuthorizedContext(prepared)
	if err != nil {
		return nil, finalCtx, err
	}
	return prepared.tool, finalCtx, nil
}

func (r *Registry) contextWithPermissionMode(ctx context.Context, name string) context.Context {
	if ctx == nil {
		return nil
	}
	if _, ok := permissionModeFromContext(ctx); ok {
		return ctx
	}
	metadata, ok := r.ToolMetadata(name)
	if !ok {
		return ctx
	}
	mode := permissionModeFromRegistry(ctx, r.permissions, metadata)
	return WithPermissionMode(ctx, string(mode))
}

// ExecuteCall runs a function call from a Responses API result and returns the
// matching function_call_output input item for the next request.
func (r *Registry) ExecuteCall(ctx context.Context, call model.OutputFunctionCall) model.InputFunctionCallOutput {
	output, err := r.ExecuteCallRecoverable(ctx, call)
	if err != nil {
		return model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText("Error: " + err.Error())}
	}
	return output
}

// ExecuteCallRecoverable allows Core to persist the tool result before the
// graph advances to the next checkpoint.
func (r *Registry) ExecuteCallRecoverable(ctx context.Context, call model.OutputFunctionCall) (model.InputFunctionCallOutput, error) {
	ctx = withCallID(ctx, call.CallID)
	ctx = r.contextWithPermissionMode(ctx, call.Name)
	identity := publictool.CallIdentityFromContext(ctx)
	identity.AgentID = model.AgentIDFromContext(ctx)
	if identity.InvocationID == "" {
		identity.InvocationID = call.CallID
	}
	ctx = publictool.WithInvocationID(ctx, identity.InvocationID)
	ctx = publictool.WithCallIdentity(ctx, identity)
	started := time.Now()
	arguments := json.RawMessage(call.Arguments)
	registeredTool, ctx, permissionErr := r.authorizedTool(ctx, call.Name, arguments)
	if permissionErr != nil {
		if errors.Is(permissionErr, ErrDeferStreamRead) {
			return model.InputFunctionCallOutput{}, permissionErr
		}
		var approvalRequired *ApprovalRequiredError
		if errors.As(permissionErr, &approvalRequired) {
			return model.InputFunctionCallOutput{}, approvalRequired
		}
		var blocker *publictool.ExecutionBlockerError
		if errors.As(permissionErr, &blocker) {
			if publictool.NoInteractiveDecisions(ctx) {
				return model.InputFunctionCallOutput{}, blocker
			}
			if reason, denied := strings.CutPrefix(blocker.Reason, "sandbox_denied: "); denied {
				data, _ := json.Marshal(map[string]string{"error": "sandbox_denied", "permission": "network", "reason": reason})
				return model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(string(data))}, nil
			}
			callOutput, _, _ := toolCallOutput(ctx, call.CallID, Result{Err: blocker}, false)
			return callOutput, nil
		}
		callOutput, _, _ := toolCallOutput(ctx, call.CallID, Result{Err: permissionErr}, false)
		return callOutput, nil
	}
	metadata, _ := r.ToolMetadata(call.Name)
	skipBudget := false
	if sb, ok := registeredTool.(selfBudgetedTool); ok && sb.selfBudgetsOutput() {
		skipBudget = true
	}
	execute := func() (model.InputFunctionCallOutput, error) {
		r.logger.Info("tool execution started", "tool", call.Name, "call_id", call.CallID)
		r.observeToolEvent(ToolEvent{Context: ctx, CallID: call.CallID, InvocationID: identity.InvocationID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID, Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Started: true})
		result := r.runWithInterceptors(ctx, registeredTool, call.CallID, call.Name, arguments, metadata)
		duration := time.Since(started)
		var suspendErr *publictool.SuspendError
		if errors.As(result.Err, &suspendErr) {
			suspendCopy := cloneSuspendError(suspendErr, call.CallID)
			if len(suspendCopy.Metadata) > 0 && !json.Valid(suspendCopy.Metadata) {
				invalidErr := errors.New("suspend metadata must be valid JSON")
				details := &publictool.ExecutionDetails{Output: "Error: " + invalidErr.Error()}
				r.logger.Warn("tool execution finished", "tool", call.Name, "call_id", call.CallID, "duration", duration, "failed", true, "canceled", false)
				r.observeToolEvent(ToolEvent{Context: ctx,
					CallID: call.CallID, InvocationID: identity.InvocationID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
					Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: details,
					Failed: true,
				})
				callOutput, _, _ := toolCallOutput(ctx, call.CallID, Result{Err: invalidErr, Details: details}, false)
				return callOutput, nil
			}
			details := result.Details
			if details == nil {
				details = &publictool.ExecutionDetails{Output: suspendCopy.Error()}
			}
			r.logger.Info("tool execution suspended", "tool", call.Name, "call_id", call.CallID, "wait_id", suspendCopy.WaitID, "duration", duration)
			r.observeToolEvent(ToolEvent{Context: ctx,
				CallID: call.CallID, InvocationID: identity.InvocationID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
				Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: details,
				Failed: false, Canceled: false,
			})
			return model.InputFunctionCallOutput{}, suspendCopy
		}
		if result.Details == nil {
			output := result.Text()
			if len(output) > 128*1024 {
				output = strings.ToValidUTF8(output[:128*1024], "") + "\n[Output truncated]"
			}
			result.Details = &publictool.ExecutionDetails{Output: output}
		}
		callOutput, truncated, origBytes := toolCallOutput(ctx, call.CallID, result, skipBudget)
		if truncated && !result.Details.Truncated {
			detailsCopy := *result.Details
			detailsCopy.Truncated = true
			detailsCopy.OriginalBytes = origBytes
			result.Details = &detailsCopy
		}
		attributes := []any{
			"tool", call.Name, "call_id", call.CallID, "duration", duration,
			"failed", result.Err != nil,
			"canceled", errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded),
		}
		if result.Err != nil {
			r.logger.Warn("tool execution finished", attributes...)
		} else {
			r.logger.Info("tool execution finished", attributes...)
		}
		r.observeToolEvent(ToolEvent{Context: ctx,
			CallID: call.CallID, InvocationID: identity.InvocationID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
			Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: result.Details,
			Failed: result.Err != nil, Canceled: errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded),
		})
		return callOutput, nil
	}
	r.mu.RLock()
	controller := r.callController
	r.mu.RUnlock()
	if controller != nil {
		output, err := controller(ctx, call, execute)
		if err != nil {
			return model.InputFunctionCallOutput{}, err
		}
		return output, nil
	}
	return execute()
}

func cloneSuspendError(src *publictool.SuspendError, fallbackWaitID string) *publictool.SuspendError {
	if src == nil {
		return nil
	}
	copied := *src
	if strings.TrimSpace(copied.WaitID) == "" {
		copied.WaitID = fallbackWaitID
	}
	if src.ResumeAt != nil {
		resumeAt := src.ResumeAt.UTC()
		copied.ResumeAt = &resumeAt
	}
	if len(src.Metadata) > 0 {
		copied.Metadata = append(json.RawMessage(nil), src.Metadata...)
	} else if src.Metadata != nil {
		copied.Metadata = json.RawMessage{}
	}
	return &copied
}

// IsConcurrencySafeCall reports conservatively whether a single tool call may
// execute concurrently with sibling parallel-safe calls in the same batch.
// Tools implementing ConcurrencySafeTool are classified per input (failing
// closed on invalid JSON or panics); other tools fall back to Metadata.ReadOnly.
func (r *Registry) IsConcurrencySafeCall(ctx context.Context, call model.OutputFunctionCall) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[call.Name]
	metadata := r.toolMetadata[call.Name]
	fallbackTool := r.mcpDefaults[call.Name].tool
	r.mu.RUnlock()
	if !exists || !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return false
	}
	args := json.RawMessage(call.Arguments)
	if len(args) > 0 && !json.Valid(args) {
		return false
	}
	if classifier, ok := registeredTool.(publictool.ConcurrencySafeTool); ok {
		return safeInvokeConcurrencyClassifier(ctx, classifier, args)
	}
	return metadata.ReadOnly
}

func safeInvokeConcurrencyClassifier(ctx context.Context, classifier publictool.ConcurrencySafeTool, args json.RawMessage) (safe bool) {
	defer func() {
		if recover() != nil {
			safe = false
		}
	}()
	return classifier.IsConcurrencySafe(ctx, args)
}

// CanExecuteWithoutApproval reports conservatively whether call can run
// without triggering interactive approval, auto-review, or a custom policy.
func (r *Registry) CanExecuteWithoutApproval(ctx context.Context, call model.OutputFunctionCall) bool {
	if r == nil || ctx == nil {
		return false
	}
	ctx = r.contextWithPermissionMode(ctx, call.Name)
	prepared, err := r.prepareToolAuthorization(ctx, call.Name, json.RawMessage(call.Arguments))
	if err != nil || prepared.commandBackground {
		return false
	}
	if ctx.Value(streamReadKey{}) == true {
		return r.streamReadAllowed(prepared.ctx, prepared)
	}
	eval := prepared.permissions.evaluateStatic(prepared.ctx, prepared.request)
	if eval.outcome != permissionStaticAllow {
		return false
	}
	if _, err := r.finalizeAuthorizedContext(prepared); err != nil {
		return false
	}
	return true
}

func (r *Registry) runWithInterceptors(ctx context.Context, registeredTool Tool, callID, name string, arguments json.RawMessage, metadata model.ToolMetadata) Result {
	if metadata.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, metadata.Timeout)
		defer cancel()
	}
	r.mu.RLock()
	interceptors := slices.Clone(r.interceptors)
	r.mu.RUnlock()

	inv := publictool.ToolInvocation{
		CallID:       callID,
		Name:         name,
		Arguments:    append(json.RawMessage(nil), arguments...),
		Metadata:     publicMetadata(metadata),
		CallIdentity: publictool.CallIdentityFromContext(ctx),
	}
	next := func(execCtx context.Context, execInv publictool.ToolInvocation) Result {
		return registeredTool.Run(execCtx, execInv.Arguments)
	}
	for i := len(interceptors) - 1; i >= 0; i-- {
		interceptor := interceptors[i]
		downstream := next
		next = func(execCtx context.Context, execInv publictool.ToolInvocation) Result {
			return interceptor(execCtx, execInv, downstream)
		}
	}
	return next(ctx, inv)
}

func (r *Registry) checkFileToolBoundary(ctx context.Context, arguments json.RawMessage, metadata model.ToolMetadata) error {
	if r == nil {
		return nil
	}
	var workspace string
	if r.workspaceRoot != nil && r.workspaceRoot.root != nil {
		workspace = r.workspaceRoot.root.Name()
	}
	rawPath, err := extractTargetPathArgument(arguments)
	if err != nil {
		return nil
	}
	kind := pathFile
	if metadata.PermissionClass == model.ToolPermissionWorkspaceRead && rawPath == "" {
		kind = pathDirectory
	}
	targetAbs, err := resolveRequestedFileTarget(workspace, rawPath, kind)
	if err != nil {
		return nil
	}
	if metadata.PermissionClass == model.ToolPermissionWorkspaceWrite {
		protected := r.currentProtectedPaths(workspace).FileWrite
		if matched, ok := IsProtectedWriteTarget(targetAbs, protected); ok {
			return protectedWriteError(rawPath, matched)
		}
	}
	if restrictCredentialReads(ctx) && metadata.PermissionClass == model.ToolPermissionWorkspaceRead {
		if matched, ok := IsSensitiveCredentialPath(targetAbs); ok {
			return fmt.Errorf("path %q is inside sensitive credential path %q and cannot be accessed with the current permissions", rawPath, matched)
		}
	}
	return nil
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type selfBudgetedTool interface {
	selfBudgetsOutput() bool
}

func toolCallOutput(ctx context.Context, callID string, result Result, skipBudget bool) (model.InputFunctionCallOutput, bool, int) {
	var (
		toolOutput model.ToolOutput
		truncated  bool
		origBytes  int
	)
	if result.ModelOutput != nil {
		if skipBudget {
			toolOutput = *result.ModelOutput
			if result.Err != nil {
				errText, errTruncated, errOrig := budgetTextWithError(ctx, "", result.Err, defaultOutputLimit)
				if errTruncated {
					truncated = true
					origBytes = errOrig
				}
				errPart := model.InputText{Text: errText}
				if toolOutput.Text != nil {
					toolOutput = model.NewToolOutputParts(model.InputText{Text: *toolOutput.Text}, errPart)
				} else {
					parts := append([]model.ContentPart(nil), toolOutput.Parts...)
					parts = append(parts, errPart)
					toolOutput = model.NewToolOutputParts(parts...)
				}
			}
		} else {
			toolOutput, truncated, origBytes = budgetModelOutputWithError(ctx, *result.ModelOutput, result.Err, defaultOutputLimit)
		}
	} else if skipBudget {
		if result.Err != nil && len(result.Err.Error()) > 4*1024 {
			budgetedErr, didTruncate, errOrig := budgetTextWithError(ctx, "", result.Err, outputLimit{maxBytes: 4 * 1024})
			if didTruncate {
				truncated = true
				origBytes = errOrig
				if strings.TrimSpace(result.Output) == "" {
					toolOutput = model.NewToolOutputText(budgetedErr)
				} else {
					toolOutput = model.NewToolOutputText(result.Output + "\n" + budgetedErr)
				}
			} else {
				toolOutput = model.NewToolOutputText(result.Text())
			}
		} else {
			toolOutput = model.NewToolOutputText(result.Text())
		}
	} else {
		var budgeted string
		budgeted, truncated, origBytes = budgetTextWithError(ctx, result.Output, result.Err, defaultOutputLimit)
		toolOutput = model.NewToolOutputText(budgeted)
	}
	return model.InputFunctionCallOutput{
		CallID: callID, Output: toolOutput, TranscriptOnly: append([]model.ContentPart(nil), result.TranscriptOnly...),
	}, truncated, origBytes
}

func (r *Registry) observeToolEvent(event ToolEvent) {
	if r == nil {
		return
	}
	r.mu.RLock()
	observer := r.eventObserver
	r.mu.RUnlock()
	if observer == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			r.logger.Warn("tool event observer panicked", "panic_type", fmt.Sprintf("%T", recovered))
		}
	}()
	observer(event)
}
