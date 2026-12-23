package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

const defaultParallelToolConcurrency = 10

type parallelApprovalPrechecker interface {
	CanExecuteWithoutApproval(context.Context, model.OutputFunctionCall) bool
}

type parallelConcurrencyClassifier interface {
	IsConcurrencySafeCall(context.Context, model.OutputFunctionCall) bool
}

func (a *Agent) executeTool(ctx context.Context, state State) (StepResult, error) {
	ensureTranscript(&state)
	if state.ExternalWaitReady {
		if state.PendingIndex < 0 || state.PendingIndex >= len(state.PendingCalls) {
			return StepResult{}, errors.New("external wait resume lost its originating tool call")
		}
		call := state.PendingCalls[state.PendingIndex]
		output := model.InputFunctionCallOutput{
			CallID: call.CallID,
			Output: a.formatExternalWaitOutput(ctx, state.ExternalWaitResult),
		}
		state.PendingExternalWait = nil
		state.ExternalWaitResult = nil
		state.ExternalWaitReady = false
		state = a.appendToolOutput(state, output)
		return a.observeBatch(ctx, state)
	}
	if state.PendingIndex == len(state.PendingCalls) && len(state.PendingCalls) > 0 {
		state.ToolRounds++
		state.PendingCalls = nil
		state.PendingIndex = 0
		state.PendingBatchOutputs = nil
		state.VisibleTools = nil
		return a.continueModel(state), nil
	}
	if state.PendingIndex < 0 || state.PendingIndex >= len(state.PendingCalls) {
		return StepResult{}, errors.New("pending tool-call index is out of range")
	}
	// A streamed prefix has already passed per-path instruction checks. Commit
	// it before checking remaining calls, whose paths can introduce new rules.
	for state.PendingIndex < len(state.PendingCalls) {
		cached, ok := state.PendingBatchOutputs[state.PendingIndex]
		if !ok || state.ApprovalDecisionReady {
			break
		}
		delete(state.PendingBatchOutputs, state.PendingIndex)
		state = a.appendToolOutput(state, cached)
	}
	if state.PendingIndex == len(state.PendingCalls) {
		return a.observeBatch(ctx, state)
	}
	if a.options.ProjectInstructionsForTool != nil {
		working := state
		newInstructions := false
		var loadErr error
		for _, pending := range state.PendingCalls[state.PendingIndex:] {
			additions, err := a.options.ProjectInstructionsForTool(ctx, working, pending)
			if err != nil {
				loadErr = err
				break
			}
			var added bool
			working.ProjectInstructions, added = mergeProjectInstructions(working.ProjectInstructions, additions)
			newInstructions = newInstructions || added
		}
		state.ProjectInstructions = working.ProjectInstructions
		if loadErr != nil {
			return a.replyWithoutToolCalls(ctx, state, "Remaining calls were skipped because project instructions could not be loaded: "+loadErr.Error())
		}
		if newInstructions {
			return a.replyWithoutToolCalls(ctx, state, "New project instructions were loaded. Remaining calls were skipped. Reconsider the requested actions under the project instructions, then retry any tools that are still needed.")
		}
	}
	call := state.PendingCalls[state.PendingIndex]
	if state.ApprovalDecisionReady {
		if state.ApprovalDecision == publictool.ApprovalDeny {
			state.PendingApproval = nil
			state.ApprovalDecision = ""
			state.ApprovalDecisionReady = false
			output := model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(fmt.Sprintf("Error: permission denied for tool %q", call.Name)),
			}
			state = a.appendToolOutput(state, output)
			return a.observeBatch(ctx, state)
		}
	}
	mode := a.permissionMode(state)
	if transition, handled, err := a.executeParallelBatch(ctx, state, mode); handled || err != nil {
		return transition, err
	}
	var output model.InputFunctionCallOutput
	switch call.Name {
	case model.CategorySelectorName:
		if len(a.currentCategories()) == 0 {
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		categories := a.visibleCategories(ctx, state, mode)
		if len(categories) == 0 {
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		category, requested, err := model.ParseCategorySelection(call.Arguments, categories)
		text := "Category selected. Its tools will be available in the next request."
		if err != nil {
			a.options.Logger.WarnContext(ctx, "tool category selection rejected",
				"selected_category", state.SelectedCategories,
				"error_type", fmt.Sprintf("%T", err),
			)
			text = "Category was not changed: " + err.Error()
		} else {
			if !contains(state.SelectedCategories, category) {
				state.SelectedCategories = append(state.SelectedCategories, category)
			}
			text = a.recordToolSelection(ctx, &state, mode, category, requested)
			a.options.Logger.InfoContext(ctx, "tool category selected", "selected_category", category, "requested_tools", requested)
		}
		output = model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(text)}
	default:
		status := a.toolAvailability(ctx, state, mode, call.Name)
		if status != runtimepermission.ToolAvailable {
			wasVisible := contains(state.VisibleTools, call.Name)
			state.PendingApproval = nil
			state.ApprovalDecision = ""
			state.ApprovalDecisionReady = false
			if status == runtimepermission.ToolDeniedByPermissionMode && state.NoInteractiveDecisions && wasVisible {
				output = model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(fmt.Sprintf("Execution blocked: tool %q is unavailable under the current permissions", call.Name))}
				state = a.appendToolOutput(state, output)
				return a.observeBatch(ctx, state)
			}
			if !wasVisible {
				a.options.Logger.WarnContext(ctx, "tool call is not in the visible tool set",
					"tool", call.Name,
					"selected_category", state.SelectedCategories,
					"visible_tools", state.VisibleTools,
					"expected_category", a.categoryForTool(call.Name),
					"availability_status", status,
				)
			}
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, status, mode, "")),
			}
			break
		}
		// Discovery is not authorization. Only recover registered categorized tools
		// that are available through the current mode and runtime context.
		if !contains(state.VisibleTools, call.Name) {
			category := a.categoryForTool(call.Name)
			discoverableCategory := ""
			if category != "" {
				categories, categoryDefs := a.visibleCategoriesWithDefs(ctx, state, mode)
				if contains(toolNames(categoryDefs[category]), call.Name) {
					if !contains(state.SelectedCategories, category) {
						state.SelectedCategories = append(state.SelectedCategories, category)
					}
					rememberSelectedTool(&state, category, call.Name)
					state.VisibleTools = append(state.VisibleTools, call.Name)
					a.options.Logger.InfoContext(ctx, "tool category automatically discovered", "tool", call.Name, "category", category, "call_id", call.CallID)
				} else {
					for _, available := range categories {
						if available.Name == category {
							discoverableCategory = category
							break
						}
					}
				}
			}
			if !contains(state.VisibleTools, call.Name) {
				state.PendingApproval = nil
				state.ApprovalDecision = ""
				state.ApprovalDecisionReady = false
				a.options.Logger.WarnContext(ctx, "tool call is not in the visible tool set",
					"tool", call.Name,
					"selected_category", state.SelectedCategories,
					"visible_tools", state.VisibleTools,
					"expected_category", category,
				)
				output = model.InputFunctionCallOutput{
					CallID: call.CallID,
					Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolAvailable, mode, discoverableCategory)),
				}
				break
			}
		}
		var err error
		output, err = a.executeBusinessTool(ctx, state, call, toolInvocationID(state, state.PendingIndex, call))
		if err != nil {
			var approvalErr *runtimepermission.ApprovalRequiredError
			if errors.As(err, &approvalErr) {
				var pathGrant *publictool.PathGrant
				if approvalErr.Request.PathGrant != nil {
					grant := *approvalErr.Request.PathGrant
					pathGrant = &grant
				}
				state.PendingApproval = &PendingToolApproval{
					CallID:                      call.CallID,
					AgentID:                     approvalErr.Request.AgentID,
					Tool:                        approvalErr.Request.Tool,
					Arguments:                   append(json.RawMessage(nil), approvalErr.Request.Arguments...),
					PathGrant:                   pathGrant,
					Reason:                      approvalErr.Request.Reason,
					Fingerprint:                 approvalErr.Request.Fingerprint,
					RequireExplicitConfirmation: approvalErr.Request.RequireExplicitConfirmation,
				}
				state.ApprovalDecision = ""
				state.ApprovalDecisionReady = false
				return StepResult{State: state, Wait: ToolApprovalContinuation}, nil
			}
			var blocker *publictool.ExecutionBlockerError
			if errors.As(err, &blocker) && state.NoInteractiveDecisions {
				state = a.appendToolOutput(state, model.InputFunctionCallOutput{CallID: call.CallID, Output: blocker.ToolOutput()})
				return a.observeBatch(ctx, state)
			}
			var suspendErr *publictool.SuspendError
			if errors.As(err, &suspendErr) {
				return a.waitForExternalSuspend(state, call, suspendErr), nil
			}
			return StepResult{}, err
		}
		state.PendingApproval = nil
		state.ApprovalDecision = ""
		state.ApprovalDecisionReady = false
	}
	state = a.appendToolOutput(state, output)
	return a.observeBatch(ctx, state)
}

func toolInvocationID(state State, callIndex int, call model.OutputFunctionCall) string {
	scope := state.InvocationScope
	agentScope := state.AgentID
	if agentScope == "" {
		agentScope = "lead"
	}
	return fmt.Sprintf("%s:%s:r%d:%d:%s", scope, agentScope, state.ToolRounds, callIndex, call.CallID)
}

func (a *Agent) delegating(s State) bool {
	// A streamed read prefix is committed before the next uncached call.
	for s.PendingIndex >= 0 && s.PendingIndex < len(s.PendingCalls) && !s.ApprovalDecisionReady {
		if _, cached := s.PendingBatchOutputs[s.PendingIndex]; !cached {
			break
		}
		s.PendingIndex++
	}
	if s.PendingIndex < 0 || s.PendingIndex >= len(s.PendingCalls) {
		return false
	}
	m, _ := a.tools.ToolMetadata(s.PendingCalls[s.PendingIndex].Name)
	return m.Delegates
}

func (a *Agent) canBatchParallelCall(ctx context.Context, state State, mode string, call model.OutputFunctionCall, baseCallID string) bool {
	meta, _ := a.tools.ToolMetadata(call.Name)
	if meta.Delegates != a.delegating(state) {
		return false
	}
	switch call.Name {
	case model.CategorySelectorName:
		return false
	}
	if !contains(state.VisibleTools, call.Name) {
		return false
	}
	if a.toolAvailability(ctx, state, mode, call.Name) != runtimepermission.ToolAvailable {
		return false
	}
	toolCtx := a.buildBusinessToolContext(ctx, state, baseCallID)
	if !a.isCallConcurrencySafe(toolCtx, call) {
		return false
	}
	if checker, ok := a.tools.(parallelApprovalPrechecker); ok {
		return checker.CanExecuteWithoutApproval(toolCtx, call)
	}
	return true
}

func (a *Agent) isCallConcurrencySafe(toolCtx context.Context, call model.OutputFunctionCall) bool {
	if a.options.ToolConcurrencySafe != nil {
		return a.options.ToolConcurrencySafe(toolCtx, call)
	}
	if a.options.ToolReadOnly != nil {
		return a.options.ToolReadOnly(call.Name)
	}
	if classifier, ok := a.tools.(parallelConcurrencyClassifier); ok {
		return classifier.IsConcurrencySafeCall(toolCtx, call)
	}
	meta, ok := a.tools.ToolMetadata(call.Name)
	return ok && meta.ReadOnly
}

type batchCompletion struct {
	idx    int
	output model.InputFunctionCallOutput
	err    error
}

func parallelToolLimit(state State) int {
	if n := state.Execution.MaxConcurrency; n > 0 && n < defaultParallelToolConcurrency {
		return n
	}
	return defaultParallelToolConcurrency
}

func (a *Agent) executeParallelBatch(ctx context.Context, state State, mode string) (StepResult, bool, error) {
	if state.ApprovalDecisionReady || len(state.PendingCalls)-state.PendingIndex < 2 {
		return StepResult{}, false, nil
	}
	limit := parallelToolLimit(state)
	if limit < 2 {
		return StepResult{}, false, nil
	}
	batchState := state
	batchStart := batchState.PendingIndex
	candidates := batchState.PendingCalls[batchStart:]
	if _, cached0 := state.PendingBatchOutputs[batchStart]; cached0 {
		return StepResult{}, false, nil
	}
	if _, cached1 := state.PendingBatchOutputs[batchStart+1]; cached1 {
		return StepResult{}, false, nil
	}
	if !a.canBatchParallelCall(ctx, batchState, mode, candidates[0], toolInvocationID(batchState, batchStart, candidates[0])) ||
		!a.canBatchParallelCall(ctx, batchState, mode, candidates[1], toolInvocationID(batchState, batchStart+1, candidates[1])) {
		return StepResult{}, false, nil
	}

	slots := make([]*batchCompletion, len(candidates))
	doneCh := make(chan batchCompletion, limit)
	nextToStart := 0
	started := 0
	inFlight := 0
	committed := 0
	stopReplenish := ctx.Err() != nil

	commitReady := func() {
		for committed < started && slots[committed] != nil && slots[committed].err == nil {
			state = a.appendToolOutput(state, slots[committed].output)
			committed++
		}
	}
	fillPool := func() {
		for !stopReplenish && nextToStart < len(candidates) && inFlight < limit {
			if ctx.Err() != nil {
				stopReplenish = true
				break
			}
			// Reclassify subsequent calls lazily before entering the pool; hitting
			// an exclusive tool or an already-completed sibling creates a strict barrier.
			if nextToStart >= 2 {
				if _, cached := state.PendingBatchOutputs[batchStart+nextToStart]; cached {
					stopReplenish = true
					break
				}
				if !a.canBatchParallelCall(ctx, batchState, mode, candidates[nextToStart], toolInvocationID(batchState, batchStart+nextToStart, candidates[nextToStart])) {
					stopReplenish = true
					break
				}
			}
			idx := nextToStart
			call := candidates[idx]
			nextToStart++
			started++
			inFlight++
			go func(idx int, call model.OutputFunctionCall) {
				// Use a deterministic turn+index-scoped invocation ID so replay and recovery reuse the recorded invocation instead of running the tool again.
				invocationID := toolInvocationID(batchState, batchStart+idx, call)
				output, err := a.executeBusinessTool(ctx, batchState, call, invocationID)
				doneCh <- batchCompletion{idx: idx, output: output, err: err}
			}(idx, call)
		}
	}

	fillPool()
	for inFlight > 0 {
		comp := <-doneCh
		inFlight--
		c := comp
		slots[comp.idx] = &c
		if comp.err != nil || ctx.Err() != nil {
			stopReplenish = true
		}
		commitReady()
		fillPool()
	}
	commitReady()

	if ctx.Err() != nil {
		return StepResult{}, true, ctx.Err()
	}
	if committed < started && slots[committed] != nil && slots[committed].err != nil {
		err := slots[committed].err
		failedCall := candidates[committed]
		cacheCompletedLaterSiblings := func() {
			for j := committed + 1; j < started; j++ {
				if slots[j] != nil && slots[j].err == nil {
					if state.PendingBatchOutputs == nil {
						state.PendingBatchOutputs = make(map[int]model.InputFunctionCallOutput)
					}
					state.PendingBatchOutputs[batchStart+j] = slots[j].output
				}
			}
		}
		var approvalErr *runtimepermission.ApprovalRequiredError
		if errors.As(err, &approvalErr) {
			cacheCompletedLaterSiblings()
			var pathGrant *publictool.PathGrant
			if approvalErr.Request.PathGrant != nil {
				grant := *approvalErr.Request.PathGrant
				pathGrant = &grant
			}
			state.PendingApproval = &PendingToolApproval{
				CallID:                      failedCall.CallID,
				AgentID:                     approvalErr.Request.AgentID,
				Tool:                        approvalErr.Request.Tool,
				Arguments:                   append(json.RawMessage(nil), approvalErr.Request.Arguments...),
				PathGrant:                   pathGrant,
				Reason:                      approvalErr.Request.Reason,
				Fingerprint:                 approvalErr.Request.Fingerprint,
				RequireExplicitConfirmation: approvalErr.Request.RequireExplicitConfirmation,
			}
			state.ApprovalDecision = ""
			state.ApprovalDecisionReady = false
			return StepResult{State: state, Wait: ToolApprovalContinuation}, true, nil
		}
		var blocker *publictool.ExecutionBlockerError
		if errors.As(err, &blocker) && state.NoInteractiveDecisions {
			state = a.appendToolOutput(state, model.InputFunctionCallOutput{CallID: failedCall.CallID, Output: blocker.ToolOutput()})
			transition, nextErr := a.observeBatch(ctx, state)
			return transition, true, nextErr
		}
		var suspendErr *publictool.SuspendError
		if errors.As(err, &suspendErr) {
			cacheCompletedLaterSiblings()
			return a.waitForExternalSuspend(state, failedCall, suspendErr), true, nil
		}
		return StepResult{}, true, err
	}
	state.PendingApproval = nil
	state.ApprovalDecision = ""
	state.ApprovalDecisionReady = false
	transition, err := a.observeBatch(ctx, state)
	return transition, true, err
}

func (a *Agent) replyWithoutToolCalls(ctx context.Context, state State, message string) (StepResult, error) {
	for index := state.PendingIndex; index < len(state.PendingCalls); index++ {
		call := state.PendingCalls[index]
		state = a.appendToolOutput(state, model.InputFunctionCallOutput{
			CallID: call.CallID, Output: model.NewToolOutputText(message),
		})
	}
	return a.observeBatch(ctx, state)
}

func (a *Agent) waitForExternalSuspend(state State, call model.OutputFunctionCall, suspendErr *publictool.SuspendError) StepResult {
	waitID := suspendErr.WaitID
	if waitID == "" {
		waitID = call.CallID
	}
	var resumeAtCopy *time.Time
	if suspendErr.ResumeAt != nil {
		ts := suspendErr.ResumeAt.UTC()
		resumeAtCopy = &ts
	}
	var metadataCopy json.RawMessage
	if len(suspendErr.Metadata) > 0 {
		metadataCopy = append(json.RawMessage(nil), suspendErr.Metadata...)
	}
	state.PendingExternalWait = &PendingExternalWait{
		WaitID:    waitID,
		CallID:    call.CallID,
		AgentID:   state.AgentID,
		Tool:      call.Name,
		Kind:      suspendErr.Kind,
		Reason:    suspendErr.Reason,
		ResumeAt:  resumeAtCopy,
		Metadata:  metadataCopy,
		PauseTurn: suspendErr.PauseTurn,
	}
	state.ExternalWaitResult = nil
	state.ExternalWaitReady = false
	state.PendingApproval = nil
	state.ApprovalDecision = ""
	state.ApprovalDecisionReady = false
	return StepResult{State: state, Wait: ExternalWaitContinuation}
}

func (a *Agent) formatExternalWaitOutput(ctx context.Context, response *ExternalWaitResponse) model.ToolOutput {
	if response == nil {
		return model.NewToolOutputText("")
	}
	budgetCtx := ctx
	if a.options.CacheWire != nil {
		budgetCtx = publictool.WithOutputObserver(budgetCtx, func(int) {
			a.options.CacheWire.RecordToolTruncation()
		})
	}
	var raw model.ToolOutput
	if response.ModelOutput != nil {
		raw = *response.ModelOutput
		if response.Err != "" {
			errPart := model.InputText{Text: "Error: " + response.Err}
			if raw.Text != nil {
				raw = model.NewToolOutputParts(model.InputText{Text: *raw.Text}, errPart)
			} else {
				parts := append([]model.ContentPart(nil), raw.Parts...)
				parts = append(parts, errPart)
				raw = model.NewToolOutputParts(parts...)
			}
		}
	} else {
		text := response.Output
		if response.Err != "" {
			if text == "" {
				text = "Error: " + response.Err
			} else {
				text += "\nError: " + response.Err
			}
		}
		raw = model.NewToolOutputText(text)
	}
	budgeted, _ := runtimepermission.BudgetModelToolOutput(budgetCtx, raw)
	return budgeted
}

// Keep only a digest across checkpoints. Observe in model order, never completion order.
type readStreak struct {
	Digest string `json:"digest"`
	Count  int    `json:"count"`
}

const repeatReadHint = "The same read returned unchanged evidence three times. Use what you have to answer the current request, or change approach if still blocked."

func (a *Agent) observeRead(state *State, output model.InputFunctionCallOutput) {
	call := state.PendingCalls[state.PendingIndex]
	meta, ok := a.tools.ToolMetadata(call.Name)
	if !ok || !meta.ReadOnly || meta.PermissionClass != model.ToolPermissionWorkspaceRead || meta.SuppressRepeatReadHint || output.Output.Text == nil {
		state.ReadStreak = readStreak{}
		return
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s", call.Name, runtimepermission.NormalizeArguments([]byte(call.Arguments)), *output.Output.Text)
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if state.ReadStreak.Digest != digest {
		state.ReadStreak = readStreak{Digest: digest}
	}
	if state.ReadStreak.Count < 3 {
		state.ReadStreak.Count++
	}
}

func (a *Agent) appendToolOutput(state State, output model.InputFunctionCallOutput) State {
	a.observeRead(&state, output)
	transcriptOnly := output.TranscriptOnly
	output.TranscriptOnly = nil
	state.History.Items = append(state.History.Items, output)
	state.Transcript.Items = append(state.Transcript.Items, output)
	if len(transcriptOnly) > 0 {
		state.Transcript.Items = append(state.Transcript.Items, model.InputMessage{
			Role: model.RoleAssistant, Content: model.NewMessageContentParts(transcriptOnly...),
		})
	}
	state.PendingIndex++
	return state
}

func (a *Agent) observeBatch(ctx context.Context, state State) (StepResult, error) {
	if state.PendingIndex < len(state.PendingCalls) {
		return StepResult{State: state}, nil
	}
	if state.ReadStreak.Count == 3 {
		state.History.Items = append(state.History.Items, model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(repeatReadHint)})
		state.ReadStreak.Count++
	}
	state.ToolRounds++
	state.PendingCalls = nil
	state.PendingIndex = 0
	state.PendingBatchOutputs = nil
	state.VisibleTools = nil
	if a.options.LoadSteeringInputs != nil {
		inputs, err := a.options.LoadSteeringInputs(ctx, state.ExecutionID, false)
		if err != nil {
			return a.failTask(state, fmt.Errorf("load steering inputs after tool round: %w", err))
		}
		if len(inputs) > 0 {
			state.PendingSteeringInputs = inputs
			state.SteeringFinalizing = false
			return StepResult{State: state}, nil
		}
	}
	return a.continueModel(state), nil
}
