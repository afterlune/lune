package agentloop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"time"

	"github.com/afterlune/lune"
	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

const defaultParallelToolConcurrency = 10

type parallelApprovalPrechecker interface {
	CanExecuteWithoutApproval(context.Context, model.OutputFunctionCall) bool
}

type parallelConcurrencyClassifier interface {
	IsConcurrencySafeCall(context.Context, model.OutputFunctionCall) bool
}

func (s State) approvalMatchesCurrentCall() bool {
	if s.PendingApproval == nil || s.PendingIndex < 0 || s.PendingIndex >= len(s.PendingCalls) {
		return false
	}
	call := s.PendingCalls[s.PendingIndex]
	return call.CallID != "" && s.PendingApproval.CallID == call.CallID && s.PendingApproval.Tool == call.Name
}

func (state State) validateBatch() error {
	if err := state.Batch.Validate(); err != nil {
		return err
	}
	for i, out := range state.PendingReceipts {
		if i < state.PendingIndex || i >= len(state.PendingCalls) || out.CallID != state.PendingCalls[i].CallID {
			return errors.New("cached tool result does not match its pending call")
		}
	}
	if _, ok := state.PendingReceipts[state.PendingIndex]; ok && (state.ApprovalDecision != "" || state.ExternalWaitResult != nil) {
		return errors.New("cached result conflicts with pending reply")
	}
	if state.ApprovalDecision != "" && (!validDecision(state.ApprovalDecision) || !state.approvalMatchesCurrentCall()) {
		return errors.New("approval does not match the pending tool call")
	}
	return nil
}

// A crash can leave receipts ahead of the step checkpoint. Restore them
// before today's instruction, permission or availability checks can skip them.
func (a *Agent) resumeBatch(ctx context.Context, state State) (StepResult, error) {
	if err := state.validateBatch(); err != nil {
		return StepResult{}, err
	}
	if lookup := a.options.SettledOutput; lookup != nil {
		for i, call := range state.Unstarted(state.recorded) {
			toolCtx := a.buildBusinessToolContext(ctx, state, toolInvocationID(state, i, call))
			out, ok, err := lookup(toolCtx, call)
			var wait *publictool.SuspendError
			if errors.As(err, &wait) {
				if i == state.PendingIndex && state.ExternalWaitResult != nil {
					waitID := wait.WaitID
					if waitID == "" {
						waitID = call.CallID
					}
					if state.ExternalWaitResult.WaitID != waitID {
						return StepResult{}, errors.New("external reply conflicts with stored wait")
					}
					continue
				}
				if i == state.PendingIndex && state.ApprovalDecision == publictool.ApprovalDeny {
					return StepResult{}, errors.New("stored wait conflicts with checkpoint")
				}
				state.bufferReceipt(i, ToolReceipt{CallID: call.CallID, Suspend: wait})
				continue
			}
			if err != nil {
				return StepResult{}, err
			}
			if ok {
				if out.CallID != call.CallID || i == state.PendingIndex && (state.ApprovalDecision == publictool.ApprovalDeny || state.ExternalWaitResult != nil) {
					return StepResult{}, errors.New("stored tool result conflicts with checkpoint")
				}
				state.bufferOutput(i, out)
			}
		}
	}
	// Publish the recovered prefix before admitting another tool. A recovered
	// approval is consumed by its own result, never by the following call.
	if _, done := state.PendingReceipts[state.PendingIndex]; done && state.ExternalWaitResult == nil {
		ensureTranscript(&state)
		return a.observeBatch(ctx, a.consumeCachedOutputs(ctx, state))
	}
	return a.runTools(ctx, state)
}

func (a *Agent) executeTool(ctx context.Context, state State) (StepResult, error) {
	if err := state.validateBatch(); err != nil {
		return StepResult{}, err
	}
	return a.runTools(ctx, state)
}

func (a *Agent) runTools(ctx context.Context, state State) (StepResult, error) {
	ensureTranscript(&state)
	if state.ExternalWaitResult != nil {
		if !state.matchesExternalWait(state.ExternalWaitResult.WaitID) || state.PendingIndex >= len(state.PendingCalls) {
			return StepResult{}, errors.New("external wait resume lost its originating tool call")
		}
		call := state.PendingCalls[state.PendingIndex]
		output := model.InputFunctionCallOutput{
			CallID: call.CallID,
			Output: a.formatExternalWaitOutput(ctx, state.ExternalWaitResult),
		}
		output.Outcome.Kind = model.OutcomeSuccess
		if state.ExternalWaitResult.Err != "" {
			output.Outcome.Kind = model.OutcomeFailure
		}
		state.ExternalWaitState = ExternalWaitState{}

		state = a.appendToolOutput(state, output)
		return a.observeBatch(ctx, state)
	}
	if state.PendingIndex == len(state.PendingCalls) && len(state.PendingCalls) > 0 {
		state.ToolRounds++
		state.clearBatch()
		state.VisibleTools = nil
		return a.continueModel(state), nil
	}
	if !state.HasCalls() {
		return StepResult{}, errors.New("pending tool-call index is out of range")
	}
	if state.ApprovalDecision == publictool.ApprovalDeny {
		call := state.PendingCalls[state.PendingIndex]
		state = a.appendToolOutput(state, model.InputFunctionCallOutput{Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, CallID: call.CallID,
			Output: model.NewToolOutputText(fmt.Sprintf("Error: permission denied for tool %q", call.Name))})
		return a.finishDeniedBatch(ctx, state)
	}
	if state.ApprovalDecision == "" {
		state = a.consumeCachedOutputs(ctx, state)
	}
	if state.PendingIndex == len(state.PendingCalls) || state.PendingReceipts[state.PendingIndex].Suspend != nil {
		return a.observeBatch(ctx, state)
	}
	if a.options.ProjectInstructionsForTool != nil {
		changed := false
		for i, call := range state.Unstarted(state.recorded) {
			toolCtx := a.buildBusinessToolContext(ctx, state, toolInvocationID(state, i, call))
			added, err := a.checkToolInstructions(toolCtx, &state, call)
			if ctx.Err() != nil {
				return StepResult{}, ctx.Err()
			}
			if err != nil {
				state.skipCall(i, err.Error()+" (tool skipped during project instruction check)")
				continue
			}
			changed = changed || added
		}
		if changed {
			for i := range state.Unstarted(state.recorded) {
				state.skipCall(i, "New project instructions were loaded. Remaining calls were skipped. Reconsider the requested actions under the project instructions, then retry any tools that are still needed.")
			}
		}
		if _, cached := state.PendingReceipts[state.PendingIndex]; cached {
			return a.observeBatch(ctx, a.consumeCachedOutputs(ctx, state))
		}
	}
	call := state.PendingCalls[state.PendingIndex]
	mode := a.permissionMode(state)
	if transition, handled, err := a.executeParallelBatch(ctx, state, mode); handled || err != nil {
		return transition, err
	}
	var output model.InputFunctionCallOutput
	switch call.Name {
	case modelruntime.CategorySelectorName:
		if len(a.currentCategories()) == 0 {
			output = model.InputFunctionCallOutput{
				CallID:  call.CallID,
				Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		categories := a.visibleCategories(ctx, state, mode)
		if len(categories) == 0 {
			output = model.InputFunctionCallOutput{
				CallID:  call.CallID,
				Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		category, requested, err := modelruntime.ParseCategorySelection(call.Arguments, categories)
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
		if err != nil {
			output.Outcome.Kind = model.OutcomeFailure
		}
	default:
		status := a.toolAvailability(ctx, state, mode, call.Name)
		if status != runtimepermission.ToolAvailable {
			wasVisible := contains(state.VisibleTools, call.Name)
			if status == runtimepermission.ToolDeniedByPermissionMode && state.NoInteractiveDecisions && wasVisible {
				output = model.InputFunctionCallOutput{CallID: call.CallID, Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText(fmt.Sprintf("Execution blocked: tool %q is unavailable under the current permissions", call.Name))}
				state = a.appendToolOutput(state, output)
				return a.finishDeniedBatch(ctx, state)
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
				CallID:  call.CallID,
				Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, status, mode, "")),
			}
			if status == runtimepermission.ToolDeniedByPermissionMode {
				return a.finishDeniedBatch(ctx, a.appendToolOutput(state, output))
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
				a.options.Logger.WarnContext(ctx, "tool call is not in the visible tool set",
					"tool", call.Name,
					"selected_category", state.SelectedCategories,
					"visible_tools", state.VisibleTools,
					"expected_category", category,
				)
				output = model.InputFunctionCallOutput{
					CallID:  call.CallID,
					Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolAvailable, mode, discoverableCategory)),
				}
				break
			}
		}
		var err error
		output, err = a.executeBusinessTool(ctx, state, call, toolInvocationID(state, state.PendingIndex, call))
		if err != nil {
			return a.handleToolError(ctx, state, call, err)
		}
	}
	state = a.appendToolOutput(state, output)
	return a.observeBatch(ctx, state)
}

func (a *Agent) finishDeniedBatch(ctx context.Context, state State) (StepResult, error) {
	// Preserve joined results, including siblings outside the current window.
	for i := range state.Unstarted(state.recorded) {
		state.skipCall(i, "Skipped because another call in this batch was denied.")
	}
	return a.observeBatch(ctx, a.consumeCachedOutputs(ctx, state))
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
	for s.PendingIndex >= 0 && s.PendingIndex < len(s.PendingCalls) && s.ApprovalDecision == "" {
		if item, cached := s.PendingReceipts[s.PendingIndex]; !cached || item.Suspend != nil {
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
	case modelruntime.CategorySelectorName:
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

func parallelToolLimit(state State) int {
	if n := state.Execution.MaxConcurrency; n > 0 && n < defaultParallelToolConcurrency {
		return n
	}
	return defaultParallelToolConcurrency
}

func (a *Agent) executeParallelBatch(ctx context.Context, state State, mode string) (StepResult, bool, error) {
	if state.ApprovalDecision != "" || len(state.PendingCalls)-state.PendingIndex < 2 {
		return StepResult{}, false, nil
	}
	limit := parallelToolLimit(state)
	if limit < 2 {
		return StepResult{}, false, nil
	}
	// Keep original indices for invocation IDs and checkpoint recovery. A
	// preflight skip between independent calls does not serialize them.
	var indices []int
	for i := state.PendingIndex; i < len(state.PendingCalls); i++ {
		if cached, ok := state.PendingReceipts[i]; ok {
			if cached.Status == model.ToolCallSkipped {
				continue
			}
			break
		}
		indices = append(indices, i)
	}
	eligible := func(i int) bool {
		index := indices[i]
		call := state.PendingCalls[index]
		return a.canBatchParallelCall(ctx, state, mode, call, toolInvocationID(state, index, call))
	}
	if len(indices) < 2 || !eligible(0) || !eligible(1) {
		return StepResult{}, false, nil
	}
	slots := lune.Dispatch(ctx, len(indices), limit, func(i int) bool { return i < 2 || eligible(i) }, func(i int) (model.InputFunctionCallOutput, error) {
		index := indices[i]
		call := state.PendingCalls[index]
		return a.executeBusinessTool(ctx, state, call, toolInvocationID(state, index, call))
	})
	if err := ctx.Err(); err != nil {
		return StepResult{}, true, err
	}
	// Stage all joined siblings before observing the first failure. Draining
	// stops at the gap and the checkpoint retains later successes.
	var failure error
	failureIndex := -1
	for i, slot := range slots {
		index := indices[i]
		var wait *publictool.SuspendError
		switch {
		case slot.Err == nil:
			state.bufferOutput(index, slot.Output)
		case errors.As(slot.Err, &wait):
			state.bufferReceipt(index, ToolReceipt{CallID: state.PendingCalls[index].CallID, Suspend: wait})
		case failure == nil:
			failure, failureIndex = slot.Err, index
		}
	}
	state = a.consumeCachedOutputs(ctx, state)
	if failureIndex == state.PendingIndex {
		transition, err := a.handleToolError(ctx, state, state.PendingCalls[state.PendingIndex], failure)
		return transition, true, err
	}
	transition, err := a.observeBatch(ctx, state)
	return transition, true, err
}

func (a *Agent) handleToolError(ctx context.Context, state State, call model.OutputFunctionCall, err error) (StepResult, error) {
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
		return StepResult{State: state, Wait: ToolApprovalContinuation}, nil
	}
	var blocker *publictool.ExecutionBlockerError
	if errors.As(err, &blocker) && state.NoInteractiveDecisions {
		state = a.appendToolOutput(state, model.InputFunctionCallOutput{CallID: call.CallID, Outcome: model.ToolOutcome{Kind: model.OutcomeFailure}, Output: blocker.ToolOutput()})
		return a.finishDeniedBatch(ctx, state)
	}
	var suspendErr *publictool.SuspendError
	if errors.As(err, &suspendErr) {
		return a.waitForExternalSuspend(state, call, suspendErr), nil
	}
	return StepResult{}, err
}

func (a *Agent) checkToolInstructions(ctx context.Context, state *State, call model.OutputFunctionCall) (bool, error) {
	additions, err := a.options.ProjectInstructionsForTool(ctx, *state, call)
	if err != nil {
		return false, err
	}
	var added bool
	state.ProjectInstructions, added = mergeProjectInstructions(state.ProjectInstructions, additions)
	return added, nil
}

func (s *State) clearBatch() {
	s.Batch = lune.Batch[model.OutputFunctionCall]{}
	s.PendingReceipts = nil
}

func (s *State) recorded(i int, _ model.OutputFunctionCall) bool {
	_, ok := s.PendingReceipts[i]
	return ok
}

func (s *State) bufferOutput(i int, out model.InputFunctionCallOutput) {
	s.bufferReceipt(i, ReceiptFromOutput(out))
}

func (s *State) bufferReceipt(i int, receipt ToolReceipt) {
	if s.PendingReceipts == nil {
		s.PendingReceipts = make(map[int]ToolReceipt)
	}
	s.PendingReceipts[i] = receipt
}

func (s *State) skipCall(i int, reason string) {
	s.bufferOutput(i, model.InputFunctionCallOutput{CallID: s.PendingCalls[i].CallID, Status: model.ToolCallSkipped, Output: model.NewToolOutputText(reason)})
}

// A serial tool is its own checkpoint boundary. Subsequent preflight
// results remain pending until the next step, including after a restart.
func (a *Agent) appendToolOutput(state State, output model.InputFunctionCallOutput) State {
	state = a.recordToolOutput(state, output)
	state.PendingIndex++
	return state
}

func (a *Agent) consumeCachedOutputs(ctx context.Context, state State) State {
	state.Batch.Drain(func(i int, call model.OutputFunctionCall) bool {
		receipt, ok := state.PendingReceipts[i]
		if !ok || receipt.Suspend != nil {
			return false
		}
		output := receipt.Result()
		delete(state.PendingReceipts, i)
		if output.Status == model.ToolCallSkipped && a.options.OnToolSkipped != nil && output.Output.Text != nil {
			a.options.OnToolSkipped(ctx, state, call, *output.Output.Text)
		}
		state = a.recordToolOutput(state, output)
		return true
	})
	return state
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
	state.ApprovalState = ApprovalState{}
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
	Failure bool   `json:"failure,omitempty"`
	Digest  string `json:"digest"`
	Count   int    `json:"count"`
}

const repeatFailureHint = "The same tool call returned the same failure three times."
const repeatReadHint = "The same read returned unchanged evidence three times."

func (a *Agent) observeRead(state *State, output model.InputFunctionCallOutput) {
	call := state.PendingCalls[state.PendingIndex]
	meta, ok := a.tools.ToolMetadata(call.Name)
	failure := output.Outcome.Failed() && (call.Name == "command" || call.Name == "edit_file" || call.Name == "write_file")
	if output.Output.Text == nil || (!failure && (!ok || !meta.ReadOnly || meta.PermissionClass != modelruntime.ToolPermissionWorkspaceRead || meta.SuppressRepeatReadHint)) {
		state.ReadStreak = readStreak{}
		return
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s", call.Name, runtimepermission.NormalizeArguments([]byte(call.Arguments)), *output.Output.Text)
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if state.ReadStreak.Digest != digest {
		state.ReadStreak = readStreak{Digest: digest, Failure: failure}
	}
	if state.ReadStreak.Count < 3 {
		state.ReadStreak.Count++
	}
}

func (a *Agent) recordToolOutput(state State, output model.InputFunctionCallOutput) State {
	// Every outcome consumes this call's decision, including a skipped call.
	state.ApprovalState = ApprovalState{}
	// Charge media in call order, including earlier results of this parallel round.
	if len(output.Output.Parts) > 0 {
		items := state.History.Items
		start := len(items)
		for start > 0 && len(items)-start < state.PendingIndex {
			if _, ok := items[start-1].(model.InputFunctionCallOutput); !ok {
				break
			}
			start--
		}
		batch := model.NewResponseInputItems(items[start:]...)
		batch.Items = append(batch.Items, output)
		if err := modelruntime.ValidateInputAttachments(batch, a.options.AttachmentLimits); err != nil {
			output.Output = model.NewToolOutputText("Error: " + err.Error() + "; request fewer or smaller media files")
		}
	}
	if output.Status != model.ToolCallSkipped {
		state.Private.Record(output.CallID, output.Private)
		a.observeRead(&state, output)
	}
	output.Private = lune.PrivateReceipt{}
	transcriptOnly := output.TranscriptOnly
	output.TranscriptOnly = nil
	outcome := output.Outcome
	if output.Status == model.ToolCallSkipped {
		outcome.Kind = model.OutcomeSkipped
	}
	output.Outcome = model.ToolOutcome{}
	start := len(state.Transcript.Items)
	state.Transcript.Items = append(state.Transcript.Items, output)
	if output.Status == model.ToolCallSkipped {
		output.Status = ""
	}
	state.History.Items = append(state.History.Items, output)
	if len(transcriptOnly) > 0 {
		state.Transcript.Items = append(state.Transcript.Items, model.InputMessage{
			DisplayOnly: true, Role: model.RoleAssistant, Content: model.NewMessageContentParts(transcriptOnly...),
		})
	}
	state.recordOrigin(start, len(state.Transcript.Items)-start, "", toolInvocationID(state, state.PendingIndex, state.PendingCalls[state.PendingIndex]))
	state.Origins[len(state.Origins)-1].Outcome = outcome
	return state
}

func (a *Agent) observeBatch(ctx context.Context, state State) (StepResult, error) {
	if state.PendingIndex < len(state.PendingCalls) {
		// Only the first as-yet unobserved call can accept a reply. Other
		// waits stay in their original slots across the checkpoint.
		if wait := state.PendingReceipts[state.PendingIndex].Suspend; wait != nil {
			delete(state.PendingReceipts, state.PendingIndex)
			return a.waitForExternalSuspend(state, state.PendingCalls[state.PendingIndex], wait), nil
		}
		return StepResult{State: state}, nil
	}
	if state.ReadStreak.Count == 3 {
		hint := repeatReadHint
		if state.ReadStreak.Failure {
			hint = repeatFailureHint
		}
		state.History.Items = append(state.History.Items, model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(hint)})
		state.ReadStreak.Count++
	}
	state.ToolRounds++
	state.clearBatch()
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
