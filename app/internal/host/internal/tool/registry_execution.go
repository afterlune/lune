package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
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

// executionFingerprint binds a session approval to the permission provider and
// optional tool-supplied implementation fingerprint.
func (r *Registry) executionFingerprint(registeredTool Tool, mode PermissionMode) string {
	workspaceIdentity := ""
	if r != nil {
		r.mu.RLock()
		workspaceIdentity = r.workspaceIdentity
		r.mu.RUnlock()
	}
	fingerprint := ComputeExecutionFingerprint(workspaceIdentity, string(mode))
	if identified, ok := unwrapPublicTool(registeredTool).(publictool.FingerprintTool); ok {
		if implementation := identified.ExecutionFingerprint(); implementation != "" {
			fingerprint += ";implementation=" + implementation
		}
	}
	return fingerprint + ";provider=" + r.permissions.provider.Fingerprint()
}

type preparedToolAuth struct {
	name        string
	tool        Tool
	authTool    publictool.AuthorizableTool
	metadata    modelruntime.ToolMetadata
	permissions *permissionSettings
	ctx         context.Context
	request     PermissionRequest
	prep        publictool.AuthorizationPrep
	pathGrant   *publictool.PathGrant
	arguments   json.RawMessage
}

func (r *Registry) prepareToolAuthorization(ctx context.Context, name string, arguments json.RawMessage) (preparedToolAuth, error) {
	if r == nil {
		return preparedToolAuth{}, errors.New("tool registry is nil")
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[name]
	metadata := r.toolMetadata[name]
	permissions := r.permissions
	fallbackTool := r.overrideDefaults[name].tool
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
	ctx = context.WithValue(ctx, resolvedModeKey{}, mode)
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return preparedToolAuth{}, fmt.Errorf("tool %q is currently unavailable", name)
	}
	// An overridden built-in tool may reclaim calls for state it already owns
	// (for example, a command ID started before an override activated).
	if fallbackOwner, ok := unwrapPublicTool(fallbackTool).(publictool.FallbackOwnerTool); ok && fallbackOwner.OwnsCall(ctx, arguments) {
		registeredTool = fallbackTool
	}
	authTool, _ := unwrapPublicTool(registeredTool).(publictool.AuthorizableTool)
	if authTool == nil {
		if fallbackAuth, ok := unwrapPublicTool(fallbackTool).(publictool.AuthorizableTool); ok {
			authTool = fallbackAuth
		}
	}
	var prep publictool.AuthorizationPrep
	if authTool != nil {
		var err error
		prep, err = authTool.PrepareAuthorization(ctx, arguments, string(mode), mode == PermissionModeReadOnly)
		if err != nil {
			return preparedToolAuth{}, err
		}
		if prep.ReadOnlyShell {
			ctx = publictool.WithReadOnlyShell(ctx, true)
		}
	}
	ctx = withApprovalArgumentNormalizer(ctx, registeredTool)
	fingerprint := r.executionFingerprint(registeredTool, profileName) + prep.ExtraFingerprint
	permissionRequest := PermissionRequest{
		profileName:                 string(profileName),
		Tool:                        name,
		AgentID:                     model.AgentIDFromContext(ctx),
		Arguments:                   append(json.RawMessage(nil), arguments...),
		Metadata:                    metadata,
		PathGrant:                   prep.PathGrant,
		Fingerprint:                 fingerprint,
		RequireExplicitConfirmation: prep.RequireExplicitConfirmation,
		requireApproval:             prep.RequireApproval,
		Reason:                      prep.Reason,
		ordinaryHostRead:            prep.OrdinaryHostRead,
	}
	return preparedToolAuth{
		name:        name,
		tool:        registeredTool,
		authTool:    authTool,
		metadata:    metadata,
		permissions: permissions,
		ctx:         ctx,
		request:     permissionRequest,
		prep:        prep,
		pathGrant:   prep.PathGrant,
		arguments:   arguments,
	}, nil
}

func (r *Registry) finalizeAuthorizedContext(p preparedToolAuth) (context.Context, error) {
	ctx := p.ctx
	if p.pathGrant != nil {
		ctx = WithApprovedPathGrant(ctx, *p.pathGrant)
	}
	if p.authTool != nil {
		var err error
		ctx, err = p.authTool.FinalizeAuthorization(ctx, p.arguments, p.prep)
		if err != nil {
			return ctx, err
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

var ErrDeferStreamRead = errors.New("defer read to tool step")

func validStreamRead(t Tool, m modelruntime.ToolMetadata, args json.RawMessage) bool {
	if m.PermissionClass != modelruntime.ToolPermissionWorkspaceRead || !m.ReadOnly {
		return false
	}
	sr, ok := unwrapPublicTool(t).(publictool.StreamReadableTool)
	return ok && sr.ValidStreamRead(args)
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
	// A directory grant may have been saved alongside the approval. It
	// cannot turn a stale approved operation into a fresh automatic one.
	if prior, ok := PreapprovedRequestFromContext(ctx); ok && prior.Tool == name && prepared.prep.ExtraFingerprint != "" && prior.Fingerprint != prepared.request.Fingerprint {
		return nil, ctx, errors.New("approved target changed; review the current target before retrying")
	}
	if err := prepared.permissions.authorize(prepared.ctx, prepared.request); err != nil {
		return nil, prepared.ctx, err
	}
	finalCtx, err := r.finalizeAuthorizedContext(prepared)
	if err != nil {
		return nil, finalCtx, err
	}
	identity := publictool.CallIdentityFromContext(finalCtx)
	identity.ToolReadOnly = prepared.metadata.ReadOnly
	return prepared.tool, publictool.WithCallIdentity(finalCtx, identity), nil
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
// loop advances to the next checkpoint.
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
			return model.InputFunctionCallOutput{Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, CallID: call.CallID, Output: blocker.ToolOutput()}, nil
		}
		callOutput, _, _ := toolCallOutput(ctx, call.CallID, Result{Err: permissionErr}, false)
		return callOutput, nil
	}
	metadata, _ := r.ToolMetadata(call.Name)
	skipBudget := false
	if sb, ok := unwrapPublicTool(registeredTool).(publictool.SelfBudgetedTool); ok && sb.SelfBudgetsOutput() {
		skipBudget = true
	}
	execute := func(execCtx context.Context) (model.InputFunctionCallOutput, error) {
		if execCtx == nil {
			execCtx = ctx
		}
		execIdentity := publictool.CallIdentityFromContext(execCtx)
		r.logger.Info("tool execution started", "tool", call.Name, "call_id", call.CallID)
		r.observeToolEvent(ToolEvent{Context: execCtx, CallID: call.CallID, InvocationID: identity.InvocationID, AttemptID: execIdentity.AttemptID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID, Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Started: true})
		result := r.runWithInterceptors(execCtx, registeredTool, call.CallID, call.Name, arguments, metadata)
		var pause *ChildPause
		if metadata.Delegates && errors.As(result.Err, &pause) {
			return model.InputFunctionCallOutput{}, pause.Cause
		}
		duration := time.Since(started)
		var suspendErr *publictool.SuspendError
		if errors.As(result.Err, &suspendErr) {
			suspendCopy := cloneSuspendError(suspendErr, call.CallID)
			if len(suspendCopy.Metadata) > 0 && !json.Valid(suspendCopy.Metadata) {
				invalidErr := errors.New("suspend metadata must be valid JSON")
				details := &publictool.ExecutionDetails{Output: "Error: " + invalidErr.Error()}
				r.logger.Warn("tool execution finished", "tool", call.Name, "call_id", call.CallID, "duration", duration, "failed", true, "canceled", false)
				r.observeToolEvent(ToolEvent{Context: execCtx,
					CallID: call.CallID, InvocationID: identity.InvocationID, AttemptID: execIdentity.AttemptID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
					Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: details,
					Failed: true,
				})
				callOutput, _, _ := toolCallOutput(execCtx, call.CallID, Result{Err: invalidErr, Details: details}, false)
				return callOutput, nil
			}
			details := result.Details
			if details == nil {
				details = &publictool.ExecutionDetails{Output: suspendCopy.Error()}
			}
			r.logger.Info("tool execution suspended", "tool", call.Name, "call_id", call.CallID, "wait_id", suspendCopy.WaitID, "duration", duration)
			r.observeToolEvent(ToolEvent{Context: execCtx,
				CallID: call.CallID, InvocationID: identity.InvocationID, AttemptID: execIdentity.AttemptID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
				Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: details,
				Failed: false, Canceled: false,
			})
			return model.InputFunctionCallOutput{}, suspendCopy
		}
		if result.Details == nil {
			details := &publictool.ExecutionDetails{Output: result.Text()}
			if len(details.Output) > 128*1024 {
				kept, _ := publictool.TruncateOutput(details.Output, publictool.OutputLimit{MaxBytes: 128 * 1024}, false)
				details.Output = kept + "\n[Output truncated]"
				details.Truncated = true
				details.OriginalBytes = len(result.Text())
			}
			result.Details = details
		}
		callOutput, truncated, origBytes := toolCallOutput(execCtx, call.CallID, result, skipBudget)
		if result.Err == nil && !truncated && execCtx.Err() == nil {
			callOutput.Private = result.Private
		}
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
		r.observeToolEvent(ToolEvent{Context: execCtx,
			CallID: call.CallID, InvocationID: identity.InvocationID, AttemptID: execIdentity.AttemptID, SessionID: identity.SessionID, TaskID: identity.TaskID, RunID: identity.RunID, ExecutionID: identity.ExecutionID, AgentID: identity.AgentID,
			Name: call.Name, Arguments: append(json.RawMessage(nil), arguments...), Duration: duration, Details: result.Details,
			Failed: result.Err != nil, Canceled: errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded),
		})
		if errors.Is(result.Err, publictool.ErrOutcomeUnknown) {
			return model.InputFunctionCallOutput{}, result.Err
		}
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
	return execute(ctx)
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
	fallbackTool := r.overrideDefaults[call.Name].tool
	r.mu.RUnlock()
	if !exists || !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return false
	}
	args := json.RawMessage(call.Arguments)
	if len(args) > 0 && !json.Valid(args) {
		return false
	}
	if classifier, ok := unwrapPublicTool(registeredTool).(publictool.ConcurrencySafeTool); ok {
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

// CanRetryAfterUnknown reports whether a tool call whose prior outcome is
// unknown is safe to retry. Only read-only tools or tools explicitly declaring
// idempotent retry support may be re-executed after an unknown outcome.
func (r *Registry) CanRetryAfterUnknown(ctx context.Context, name string, args json.RawMessage) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	registeredTool, exists := r.tools[name]
	metadata := r.toolMetadata[name]
	fallbackTool := r.overrideDefaults[name].tool
	r.mu.RUnlock()
	if !exists || !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return false
	}
	if len(args) > 0 && !json.Valid(args) {
		return false
	}
	if metadata.ReadOnly {
		return true
	}
	if idem, ok := unwrapPublicTool(registeredTool).(publictool.IdempotentTool); ok {
		return safeInvokeIdempotentRetry(ctx, idem, args)
	}
	return false
}

func safeInvokeIdempotentRetry(ctx context.Context, idem publictool.IdempotentTool, args json.RawMessage) (safe bool) {
	defer func() {
		if recover() != nil {
			safe = false
		}
	}()
	return idem.SupportsIdempotentRetry(ctx, args)
}

// CanExecuteWithoutApproval reports conservatively whether call can run
// without triggering interactive approval or a custom policy.
func (r *Registry) CanExecuteWithoutApproval(ctx context.Context, call model.OutputFunctionCall) bool {
	if r == nil || ctx == nil {
		return false
	}
	ctx = r.contextWithPermissionMode(ctx, call.Name)
	prepared, err := r.prepareToolAuthorization(ctx, call.Name, json.RawMessage(call.Arguments))
	if err != nil || prepared.prep.Background {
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

// ChildPause propagates a durable child pause without encoding it as tool output.
type ChildPause struct{ Cause error }

func (e *ChildPause) Error() string { return e.Cause.Error() }

func (r *Registry) runWithInterceptors(ctx context.Context, registeredTool Tool, callID, name string, arguments json.RawMessage, metadata modelruntime.ToolMetadata) Result {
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

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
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
	outcome := model.ToolOutcome{Kind: model.OutcomeSuccess}
	if result.Err != nil {
		outcome.Kind = model.OutcomeFailure
	}
	if errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, context.DeadlineExceeded) {
		outcome.Kind = model.OutcomeCancelled
	}
	if result.Details != nil && result.Details.Command != nil {
		outcome = result.Details.Command.Command.Outcome(outcome.Kind)
	}
	return model.InputFunctionCallOutput{
		Outcome: outcome, CallID: callID, Output: toolOutput, TranscriptOnly: append([]model.ContentPart(nil), result.TranscriptOnly...),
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

// LookupInvocation can only recover plain text results. An interceptor may have
// transformed the output, so it must not be skipped when reconstructing one.
func (r *Registry) LookupInvocation(ctx context.Context, name string, args json.RawMessage) (publictool.InvocationResult, bool, error) {
	if r == nil {
		return publictool.InvocationResult{}, false, nil
	}
	r.mu.RLock()
	registered := r.tools[name]
	fallback := r.overrideDefaults[name].tool
	intercepted := len(r.interceptors) != 0
	r.mu.RUnlock()
	if owner, ok := unwrapPublicTool(fallback).(publictool.FallbackOwnerTool); ok && owner.OwnsCall(ctx, args) {
		registered = fallback
	}
	lookup, ok := unwrapPublicTool(registered).(publictool.InvocationLookup)
	if !ok || intercepted {
		return publictool.InvocationResult{}, false, nil
	}
	out, found, err := lookup.LookupInvocation(ctx, args)
	if err != nil || !found {
		return publictool.InvocationResult{}, false, err
	}
	if len(out.Output) > publictool.OutputMaxBytes {
		return publictool.InvocationResult{}, false, errors.New("recovered output exceeds tool budget")
	}
	return out, true, nil
}

// RecheckApproval prepares the same operation at the intersected mode without
// executing it or calling the interactive handler. A mode change must not
// transfer approval to a different tool implementation or path.
func (r *Registry) RecheckApproval(ctx context.Context, original, mode string, approval PreapprovedRequest, explicit bool) (string, error) {
	if original == "" || mode == "" {
		return "", errors.New("approval permission mode is missing")
	}
	prepare := func(profile string) (preparedToolAuth, error) {
		return r.prepareToolAuthorization(WithPermissionMode(ctx, profile), approval.Tool, approval.Arguments)
	}
	old, err := prepare(original)
	if err != nil {
		return "", err
	}
	if old.request.Fingerprint != approval.Fingerprint {
		return "", errors.New("approval no longer matches the tool")
	}
	next := old
	if original != mode {
		next, err = prepare(mode)
		if err != nil {
			return "", err
		}
	}
	if next.request.RequireExplicitConfirmation != explicit || next.request.PathGrant != nil && (approval.PathGrant == nil || *next.request.PathGrant != *approval.PathGrant) {
		return "", errors.New("approval scope changed")
	}
	approval.Fingerprint = next.request.Fingerprint
	check := WithPreapprovedRequest(WithDurableApproval(next.ctx, true), approval)
	if err = next.permissions.authorize(check, next.request); err != nil {
		return "", err
	}
	return approval.Fingerprint, nil
}
