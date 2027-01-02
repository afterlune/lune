package tool

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
	target, ctx, err := r.authorizedTool(ctx, name, arguments)
	if err != nil {
		return Result{Err: err}
	}
	return r.runWithInterceptors(ctx, target.tool, callIDFromContext(ctx), name, arguments, target.metadata)
}

// Select once: the group may change while authorization or persistence is in
// progress. The executor, approval and receipt must describe the same target.
type executionTarget struct {
	tool, fallback Tool
	metadata       modelruntime.ToolMetadata
	fingerprint    string
}

func (r *Registry) target(ctx context.Context, name string, args json.RawMessage) executionTarget {
	r.mu.RLock()
	t, meta, original, definition := r.tools[name], r.toolMetadata[name], r.overrideDefaults[name], r.definitions[name]
	r.mu.RUnlock()
	if t == nil {
		return executionTarget{}
	}
	if owner, ok := unwrapPublicTool(original.tool).(publictool.FallbackOwnerTool); ok && owner.OwnsCall(ctx, args) {
		t, meta.Owner, definition = original.tool, original.owner, original.definition
	}
	impl := unwrapPublicTool(t)
	typ := reflect.TypeOf(impl)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	var id string
	if identified, ok := impl.(publictool.FingerprintTool); ok {
		id = identified.ExecutionFingerprint()
	}
	class := r.permissions.classes[meta.PermissionClass]
	// Hash a quoted tuple so opaque device IDs cannot alter other fields.
	key := fmt.Sprintf("%q:%q:%q:%q:%q:%q:%t:%t:%t", name, meta.Owner, typ.PkgPath(), typ.String(), id, meta.PermissionClass, class.ReadOnly, meta.ReadOnly, meta.Delegates)
	// Bind the registered snapshot, including an override's effective schema.
	key += fmt.Sprintf(":%q:%x:%t:%t", definition.Description, sha256.Sum256(definition.Parameters), definition.Strict != nil, definition.Strict != nil && *definition.Strict)
	return executionTarget{tool: t, fallback: original.tool, metadata: meta, fingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(key)))}
}

func (t executionTarget) binding(ctx context.Context, args json.RawMessage) ExecutionBinding {
	b := ExecutionBinding{Fingerprint: t.fingerprint, Delegates: t.metadata.Delegates}
	if len(args) > 0 && !json.Valid(args) {
		return b
	}
	if t.metadata.ReadOnly {
		b.RetryAllowed = true
	} else if idem, ok := unwrapPublicTool(t.tool).(publictool.IdempotentTool); ok {
		b.RetryAllowed = safeInvokeIdempotentRetry(ctx, idem, args)
	}
	return b
}

type preparedToolAuth struct {
	executionTarget
	name        string
	authTool    publictool.AuthorizableTool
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
	target := r.target(ctx, name, arguments)
	registeredTool, metadata, fallbackTool := target.tool, target.metadata, target.fallback
	if registeredTool == nil {
		return preparedToolAuth{}, errors.New("unknown tool: " + name)
	}
	if ctx.Value(streamReadKey{}) == true && !validStreamRead(registeredTool, metadata, arguments) {
		return preparedToolAuth{}, ErrDeferStreamRead
	}
	permissions := r.permissions
	profileName := permissionModeFromRegistry(ctx, permissions)
	profile, ok := permissions.provider.Resolve(string(profileName))
	if !ok {
		return preparedToolAuth{}, fmt.Errorf("unknown permission profile %q", profileName)
	}
	mode := executionMode(profile)
	ctx = context.WithValue(ctx, resolvedModeKey{}, mode)
	if !toolRuntimeAvailable(ctx, registeredTool, fallbackTool) {
		return preparedToolAuth{}, fmt.Errorf("tool %q is currently unavailable", name)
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
	r.mu.RLock()
	workspace := r.workspaceIdentity
	r.mu.RUnlock()
	fingerprint := ComputeExecutionFingerprint(workspace, string(profileName)) + fmt.Sprintf(";provider=%q;target=%s", permissions.provider.Fingerprint(), target.fingerprint) + prep.ExtraFingerprint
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
		name:            name,
		executionTarget: target,
		authTool:        authTool,
		permissions:     permissions,
		ctx:             ctx,
		request:         permissionRequest,
		prep:            prep,
		pathGrant:       prep.PathGrant,
		arguments:       arguments,
	}, nil
}

func (r *Registry) finalizeAuthorizedContext(p preparedToolAuth) (context.Context, error) {
	ctx := p.ctx
	if p.pathGrant != nil {
		ctx = publictool.WithApprovedPathGrant(ctx, *p.pathGrant)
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
	if m.PermissionClass != publictool.PermissionWorkspaceRead || !m.ReadOnly {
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

func (r *Registry) authorizedTool(ctx context.Context, name string, arguments json.RawMessage) (executionTarget, context.Context, error) {
	prepared, err := r.prepareToolAuthorization(ctx, name, arguments)
	if err != nil {
		return executionTarget{}, ctx, err
	}
	if ctx.Value(streamReadKey{}) == true && !r.streamReadAllowed(prepared.ctx, prepared) {
		return executionTarget{}, ctx, ErrDeferStreamRead
	}
	// A directory grant may have been saved alongside the approval. It
	// cannot turn a stale approved operation into a fresh automatic one.
	if prior, ok := PreapprovedRequestFromContext(ctx); ok && prior.Tool == name && prior.Fingerprint != prepared.request.Fingerprint {
		return executionTarget{}, ctx, errors.New("approved target changed; review the current target before retrying")
	}
	if err := prepared.permissions.authorize(prepared.ctx, prepared.request); err != nil {
		return executionTarget{}, prepared.ctx, err
	}
	finalCtx, err := r.finalizeAuthorizedContext(prepared)
	if err != nil {
		return executionTarget{}, finalCtx, err
	}
	identity := publictool.CallIdentityFromContext(finalCtx)
	identity.ToolReadOnly = prepared.metadata.ReadOnly
	return prepared.executionTarget, publictool.WithCallIdentity(finalCtx, identity), nil
}

func (r *Registry) contextWithPermissionMode(ctx context.Context, name string) context.Context {
	if ctx == nil {
		return nil
	}
	if publictool.PermissionModeFromContext(ctx) != "" {
		return ctx
	}
	_, ok := r.ToolMetadata(name)
	if !ok {
		return ctx
	}
	return publictool.WithPermissionMode(ctx, string(r.permissions.modeValue()))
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
	target, ctx, permissionErr := r.authorizedTool(ctx, call.Name, arguments)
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
	registeredTool, metadata := target.tool, target.metadata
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
		output, err := controller(ctx, call, target.binding(ctx, arguments), execute)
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

// RecoveryBinding describes the current target. Only the persisted binding
// of an earlier call can establish whether it was safe to retry.
func (r *Registry) RecoveryBinding(ctx context.Context, name string, args json.RawMessage) ExecutionBinding {
	t := r.target(ctx, name, args)
	if t.tool == nil || !toolRuntimeAvailable(ctx, t.tool, t.fallback) {
		return ExecutionBinding{}
	}
	return t.binding(ctx, args)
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
	// A command may reserve a smaller error suffix to keep its JSON
	// envelope intact. All paths still enforce the shared hard ceiling.
	if result.ModelOutput != nil {
		toolOutput, truncated, origBytes = publictool.BudgetModelOutputWithError(ctx, *result.ModelOutput, result.Err, publictool.OutputLimit{})
	} else if skipBudget && result.Err != nil && len(result.Err.Error()) > publictool.SelfBudgetedErrorBytes && len(result.Output)+1+publictool.SelfBudgetedErrorBytes <= publictool.OutputMaxBytes {
		var text string
		text, truncated, origBytes = publictool.BudgetTextWithError(ctx, "", result.Err, publictool.OutputLimit{MaxBytes: publictool.SelfBudgetedErrorBytes})
		if strings.TrimSpace(result.Output) != "" {
			text = result.Output + "\n" + text
		}
		toolOutput = model.NewToolOutputText(text)
	} else {
		text, cut, size := publictool.BudgetTextWithError(ctx, result.Output, result.Err, publictool.OutputLimit{})
		toolOutput, truncated, origBytes = model.NewToolOutputText(text), cut, size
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
func (r *Registry) LookupInvocation(ctx context.Context, name string, args json.RawMessage, expected string) (publictool.InvocationResult, bool, error) {
	if r == nil || expected == "" {
		return publictool.InvocationResult{}, false, nil
	}
	t := r.target(ctx, name, args)
	if t.fingerprint != expected {
		return publictool.InvocationResult{}, false, nil
	}
	r.mu.RLock()
	intercepted := len(r.interceptors) != 0
	r.mu.RUnlock()
	lookup, ok := unwrapPublicTool(t.tool).(publictool.InvocationLookup)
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

// VerifyDeviceReceipt checks the same captured implementation that provided
// the binding. A removed, replaced or unavailable device stays pending.
func (r *Registry) VerifyDeviceReceipt(ctx context.Context, name string, args json.RawMessage, expected, waitID string, metadata json.RawMessage, receipt string) (string, error) {
	target := r.target(ctx, name, args)
	if expected == "" || target.fingerprint != expected || !toolRuntimeAvailable(ctx, target.tool, target.fallback) {
		return "", errors.New("original device is unavailable or has changed")
	}
	verifier, ok := unwrapPublicTool(target.tool).(publictool.DeviceReceiptVerifier)
	if !ok {
		return "", errors.New("device cannot verify this receipt")
	}
	return verifier.VerifyDeviceReceipt(ctx, waitID, metadata, receipt)
}

// RecheckApproval prepares the same operation at the intersected mode without
// executing it or calling the interactive handler. A mode change must not
// transfer approval to a different tool implementation or path.
func (r *Registry) RecheckApproval(ctx context.Context, original, mode string, approval PreapprovedRequest, explicit bool) (string, error) {
	if original == "" || mode == "" {
		return "", errors.New("approval permission mode is missing")
	}
	prepare := func(profile string) (preparedToolAuth, error) {
		return r.prepareToolAuthorization(publictool.WithPermissionMode(ctx, profile), approval.Tool, approval.Arguments)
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
	if next.fingerprint != old.fingerprint || next.request.RequireExplicitConfirmation != explicit || next.request.PathGrant != nil && (approval.PathGrant == nil || *next.request.PathGrant != *approval.PathGrant) {
		return "", errors.New("approval scope changed")
	}
	approval.Fingerprint = next.request.Fingerprint
	check := WithPreapprovedRequest(WithDurableApproval(next.ctx, true), approval)
	if err = next.permissions.authorize(check, next.request); err != nil {
		return "", err
	}
	return approval.Fingerprint, nil
}
