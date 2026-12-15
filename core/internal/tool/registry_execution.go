package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	return fingerprint
}

// executionShell names the shell commands run under, mirroring directExecutor.
func executionShell() string {
	if runtime.GOOS == "windows" {
		return "cmd.exe"
	}
	return "/bin/sh"
}

func (r *Registry) authorizedTool(ctx context.Context, name string, arguments json.RawMessage) (Tool, context.Context, error) {
	if r == nil {
		return nil, ctx, errors.New("tool registry is nil")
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
	if !exists {
		return nil, ctx, errors.New("unknown tool: " + name)
	}
	mode := permissionModeFromRegistry(ctx, permissions, metadata)
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return nil, ctx, fmt.Errorf("tool %q is currently unavailable", name)
	}
	// Command IDs issued by the built-in backend remain usable after an MCP
	// override reconnects. Check ownership before selecting the original backend.
	if _, native := registeredTool.(CommandControlTool); !native && nativeControl.Manager != nil &&
		nativeControl.authorizeCommand(ctx, arguments) == nil {
		registeredTool = nativeControl
	}
	var (
		commandRequest struct {
			Command string `json:"command"`
		}
		destructiveReason string
	)
	if metadata.PermissionClass == model.ToolPermissionCommand {
		if json.Unmarshal(arguments, &commandRequest) == nil && commandRequest.Command != "" {
			if reason := extremeDangerCommandReason(commandRequest.Command); reason != "" {
				return nil, ctx, &publictool.ExecutionBlockerError{Tool: name, Reason: "command matches a blocked dangerous pattern: " + reason}
			}
			destructiveReason = destructiveConfirmReason(commandRequest.Command)
		}
	}
	if control, ok := registeredTool.(CommandControlTool); ok {
		if err := control.authorizeCommand(ctx, arguments); err != nil {
			return nil, ctx, err
		}
	}
	var pathGrant *publictool.PathGrant
	if pathPolicy != nil {
		grant, err := pathPolicy.PathAccessRequest(ctx, arguments)
		if err != nil {
			return nil, ctx, err
		}
		pathGrant = grant
		if err := r.checkFileToolBoundary(ctx, arguments, metadata); err != nil {
			return nil, ctx, err
		}
	}
	var planSandboxUnavailableReason string
	if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionCommand {
		if _, isControl := registeredTool.(CommandControlTool); !isControl {
			cmdTool, isCmdTool := registeredTool.(CommandTool)
			if !isCmdTool || !cmdTool.supportsReadOnlySandbox() {
				planSandboxUnavailableReason = fmt.Sprintf("tool %q requires an active OS read-only, network-isolated sandbox in Plan mode", name)
			} else if mode != PermissionModeReadOnly {
				ctx = publictool.WithPlanReadOnlyShell(ctx, true)
			}
		}
	}
	fingerprint := r.executionFingerprint(registeredTool, mode)
	permissionRequest := PermissionRequest{
		Tool: name, AgentID: model.AgentIDFromContext(ctx), Arguments: append(json.RawMessage(nil), arguments...), Metadata: metadata,
		PathGrant:                    pathGrant,
		Fingerprint:                  fingerprint,
		RequireExplicitConfirmation:  destructiveReason != "",
		PlanSandboxUnavailableReason: planSandboxUnavailableReason,
	}
	if destructiveReason != "" {
		if PlanModeFromContext(ctx) {
			permissionRequest.AutoReviewReason = "Irreversible destructive commands are not allowed in Plan mode: " + destructiveReason
		} else {
			permissionRequest.AutoReviewReason = "Irreversible destructive operation requires explicit confirmation: " + destructiveReason
		}
	}
	if err := permissions.authorize(ctx, permissionRequest); err != nil {
		return nil, ctx, err
	}
	if cmdTool, isCmdTool := registeredTool.(CommandTool); isCmdTool {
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
				return nil, ctx, &publictool.ExecutionBlockerError{Tool: name, Reason: err.Error()}
			}
			return nil, ctx, err
		}
		ctx = withEffectiveSandboxPolicy(ctx, policy)
	}
	if pathGrant != nil {
		ctx = WithApprovedPathGrant(ctx, *pathGrant)
	}
	if metadata.PermissionClass == model.ToolPermissionCommand && publictool.NoInteractiveDecisions(ctx) {
		var request struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(arguments, &request) == nil && request.Command != "" {
			if highRiskCommandReason(request.Command) != "" && !commandApproved(request.Command, publictool.PlanAuthorizationFromContext(ctx).ApprovedHighRiskCommands) {
				return nil, ctx, &publictool.ExecutionBlockerError{Tool: name, Reason: "high-risk command is not individually approved in the plan"}
			}
		}
	}
	return registeredTool, ctx, nil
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
		var approvalRequired *ApprovalRequiredError
		if errors.As(permissionErr, &approvalRequired) {
			return model.InputFunctionCallOutput{}, approvalRequired
		}
		var blocker *publictool.ExecutionBlockerError
		if errors.As(permissionErr, &blocker) {
			if publictool.NoInteractiveDecisions(ctx) {
				return model.InputFunctionCallOutput{}, blocker
			}
			return toolCallOutput(ctx, call.CallID, Result{Err: blocker}), nil
		}
		return toolCallOutput(ctx, call.CallID, Result{Err: permissionErr}), nil
	}
	metadata, _ := r.ToolMetadata(call.Name)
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
				return toolCallOutput(ctx, call.CallID, Result{Err: invalidErr, Details: details}), nil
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
		return toolCallOutput(ctx, call.CallID, result), nil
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

// CanExecuteWithoutApproval reports conservatively whether call can run
// without triggering interactive approval, auto-review, or a custom policy.
func (r *Registry) CanExecuteWithoutApproval(ctx context.Context, call model.OutputFunctionCall) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[call.Name]
	metadata := r.toolMetadata[call.Name]
	permissions := r.permissions
	fallbackTool := r.mcpDefaults[call.Name].tool
	pathPolicy, _ := registeredTool.(PathAccessTool)
	if builtInPolicy, ok := fallbackTool.(PathAccessTool); ok {
		pathPolicy = builtInPolicy
	}
	r.mu.RUnlock()
	if !exists || permissions.hasCustomPolicy() {
		return false
	}
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return false
	}
	mode := permissionModeFromRegistry(ctx, permissions, metadata)
	disposition := permissionPolicy(mode, metadata.PermissionClass)
	if disposition == permissionDenied {
		return false
	}
	if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionWorkspaceWrite {
		return false
	}
	if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionCommand && mode != PermissionModeReadOnly {
		if _, isControl := registeredTool.(CommandControlTool); !isControl {
			cmdTool, isCmdTool := registeredTool.(CommandTool)
			if !isCmdTool || !cmdTool.supportsReadOnlySandbox() {
				return false
			}
		}
	}
	args := json.RawMessage(call.Arguments)
	if pathPolicy != nil {
		grant, err := pathPolicy.PathAccessRequest(ctx, args)
		if err != nil {
			return false
		}
		if grant != nil && mode != PermissionModeFullAccess &&
			!PathGrantAllows(publictool.PlanAuthorizationFromContext(ctx).Paths, *grant) &&
			!SessionPathGrantStoreFromContext(ctx).Allows(*grant) {
			return false
		}
	}
	if disposition == permissionNeedsApproval {
		planSandboxedCommand := false
		if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionCommand && mode != PermissionModeReadOnly {
			if cmdTool, ok := registeredTool.(CommandTool); ok && cmdTool.supportsReadOnlySandbox() {
				planSandboxedCommand = true
			} else if _, isControl := registeredTool.(CommandControlTool); !isControl {
				return false
			}
		}
		req := PermissionRequest{
			Tool:        call.Name,
			AgentID:     model.AgentIDFromContext(ctx),
			Arguments:   args,
			Metadata:    metadata,
			Fingerprint: r.executionFingerprint(registeredTool, mode),
		}
		planApproved := planAuthorizes(ctx, req)
		sessionApproved := false
		if store := SessionApprovalStoreFromContext(ctx); store != nil && store.Allows(req.Tool, req.Arguments, req.Fingerprint) {
			sessionApproved = true
		}
		if !planApproved && !sessionApproved && !planSandboxedCommand {
			return false
		}
	}
	if metadata.PermissionClass == model.ToolPermissionCommand {
		var commandRequest struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(args, &commandRequest) == nil && commandRequest.Command != "" {
			if destructiveConfirmReason(commandRequest.Command) != "" {
				return false
			}
		}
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
	if PlanModeFromContext(ctx) && metadata.PermissionClass == model.ToolPermissionWorkspaceRead {
		if matched, ok := IsSensitiveCredentialPath(targetAbs); ok {
			return fmt.Errorf("path %q is inside sensitive credential path %q and cannot be accessed in Plan mode", rawPath, matched)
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

func toolCallOutput(ctx context.Context, callID string, result Result) model.InputFunctionCallOutput {
	toolOutput := model.NewToolOutputText(result.Text())
	if result.ModelOutput != nil {
		toolOutput, _ = BudgetModelToolOutput(ctx, *result.ModelOutput)
		if result.Err != nil {
			errPart := model.InputText{Text: "Error: " + result.Err.Error()}
			if toolOutput.Text != nil {
				toolOutput = model.NewToolOutputParts(model.InputText{Text: *toolOutput.Text}, errPart)
			} else {
				parts := append([]model.ContentPart(nil), toolOutput.Parts...)
				parts = append(parts, errPart)
				toolOutput = model.NewToolOutputParts(parts...)
			}
		}
	}
	return model.InputFunctionCallOutput{
		CallID: callID, Output: toolOutput, TranscriptOnly: append([]model.ContentPart(nil), result.TranscriptOnly...),
	}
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
