package agentgraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
)

const defaultParallelToolConcurrency = 8

type parallelApprovalPrechecker interface {
	CanExecuteWithoutApproval(context.Context, model.OutputFunctionCall) bool
}

func (a *Agent) executeLeadTool(ctx context.Context, call graph.CallInfo, state State) (graph.Transition[State], error) {
	return a.executeTool(ctx, call, state)
}

func (a *Agent) executeTeamTool(ctx context.Context, call graph.CallInfo, state State) (graph.Transition[State], error) {
	return a.executeTool(ctx, call, state)
}

func (a *Agent) executeTool(ctx context.Context, info graph.CallInfo, state State) (graph.Transition[State], error) {
	ensureTranscript(&state)
	if state.UserAnswerReady {
		call := state.PendingCalls[state.PendingIndex]
		encoded, err := json.Marshal(state.UserAnswers)
		if err != nil {
			return graph.Transition[State]{}, err
		}
		output := model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(string(encoded))}
		state.UserQuestions = nil
		state.UserAnswers, state.UserAnswerReady = nil, false
		state = appendToolOutput(state, output)
		return a.nextToolTransition(ctx, state)
	}
	if state.SubagentDispatchReady {
		if state.PendingIndex < 0 || state.PendingIndex >= len(state.PendingCalls) {
			return graph.Transition[State]{}, errors.New("subagent dispatch resume lost its originating tool call")
		}
		call := state.PendingCalls[state.PendingIndex]
		output := model.InputFunctionCallOutput{
			CallID: call.CallID,
			Output: model.NewToolOutputText(formatTeamDispatchOutput(state, state.SubagentDispatchResults)),
		}
		state.PendingSubagentDispatch = nil
		state.SubagentDispatchResults = nil
		state.SubagentDispatchReady = false
		state = clearTeamDispatchState(state)
		state = appendToolOutput(state, output)
		return a.nextToolTransition(ctx, state)
	}
	if state.ExternalWaitReady {
		if state.PendingIndex < 0 || state.PendingIndex >= len(state.PendingCalls) {
			return graph.Transition[State]{}, errors.New("external wait resume lost its originating tool call")
		}
		call := state.PendingCalls[state.PendingIndex]
		output := model.InputFunctionCallOutput{
			CallID: call.CallID,
			Output: a.formatExternalWaitOutput(ctx, state.ExternalWaitResult),
		}
		state.PendingExternalWait = nil
		state.ExternalWaitResult = nil
		state.ExternalWaitReady = false
		state = appendToolOutput(state, output)
		return a.nextToolTransition(ctx, state)
	}
	if state.PendingIndex == len(state.PendingCalls) && len(state.PendingCalls) > 0 {
		state.ToolRounds++
		state.PendingCalls = nil
		state.PendingIndex = 0
		state.VisibleTools = nil
		return a.nextModelTransition(state), nil
	}
	if state.PendingIndex < 0 || state.PendingIndex >= len(state.PendingCalls) {
		return graph.Transition[State]{}, errors.New("pending tool-call index is out of range")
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
			return a.replyWithoutToolCalls(ctx, state, "No tools in this call were run because project instructions could not be loaded: "+loadErr.Error())
		}
		if newInstructions {
			return a.replyWithoutToolCalls(ctx, state, "New project instructions were loaded. No tools in this call were run. Reconsider the requested actions under the project instructions, then retry any tools that are still needed.")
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
			state = appendToolOutput(state, output)
			return a.nextToolTransition(ctx, state)
		}
	}
	mode := a.permissionMode(state)
	if transition, handled, err := a.executeReadOnlyBatch(ctx, info, state, mode); handled || err != nil {
		return transition, err
	}
	var output model.InputFunctionCallOutput
	switch call.Name {
	case askUserToolName:
		if state.NoInteractiveDecisions && !state.TeamBranch {
			return a.blockExecution(ctx, state, call.CallID, call.Name, "execution requires a user decision that was not resolved during planning"), nil
		}
		if !a.options.AskUser || state.TeamBranch {
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		questions, err := parseUserQuestion(call.Arguments)
		if err != nil {
			output = model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText("Question request rejected: " + err.Error())}
		} else {
			state.UserQuestions = questions
			return graph.Wait(state, UserQuestionContinuation, toolNode), nil
		}
	case teamDispatchToolName:
		if a.options.Team == nil || !contains(state.VisibleTools, teamDispatchToolName) {
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		transition, result, err := a.dispatchTeam(ctx, state, call, info.CallID)
		if err != nil {
			return graph.Transition[State]{}, err
		}
		if result == nil {
			return transition, nil
		}
		output = *result
	case model.CategorySelectorName:
		if len(a.currentCategories()) == 0 {
			output = model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText(unavailableToolMessageForStatus(call.Name, runtimepermission.ToolUnavailableAtRuntime, mode, "")),
			}
			break
		}
		categories := a.visibleCategories(ctx, state, mode, state.PlanMode)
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
		status := a.toolAvailability(ctx, state, mode, state.PlanMode, call.Name)
		if status != runtimepermission.ToolAvailable {
			wasVisible := contains(state.VisibleTools, call.Name)
			state.PendingApproval = nil
			state.ApprovalDecision = ""
			state.ApprovalDecisionReady = false
			if status == runtimepermission.ToolDeniedByPermissionMode && state.NoInteractiveDecisions && !state.TeamBranch && wasVisible {
				return a.blockExecution(ctx, state, call.CallID, call.Name, fmt.Sprintf("%s is outside the permissions approved for this plan", call.Name)), nil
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
		// that are available through the current mode, Plan mode, and runtime context.
		if !contains(state.VisibleTools, call.Name) {
			category := a.categoryForTool(call.Name)
			discoverableCategory := ""
			if category != "" {
				categories, categoryDefs := a.visibleCategoriesWithDefs(ctx, state, mode, state.PlanMode)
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
		output, err = a.executeBusinessTool(ctx, state, call, info.CallID)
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
					AutoReviewReason:            approvalErr.Request.AutoReviewReason,
					Fingerprint:                 approvalErr.Request.Fingerprint,
					RequireExplicitConfirmation: approvalErr.Request.RequireExplicitConfirmation,
				}
				state.ApprovalDecision = ""
				state.ApprovalDecisionReady = false
				nextNode := toolNode
				if state.TeamBranch {
					nextNode = teamToolNode
				}
				return graph.Wait(state, ToolApprovalContinuation, nextNode), nil
			}
			var blocker *publictool.ExecutionBlockerError
			if errors.As(err, &blocker) && state.NoInteractiveDecisions && !state.TeamBranch {
				return a.blockExecution(ctx, state, call.CallID, blocker.Tool, blocker.Error()), nil
			}
			var suspendErr *publictool.SuspendError
			if errors.As(err, &suspendErr) {
				return a.waitForExternalSuspend(state, call, suspendErr), nil
			}
			return graph.Transition[State]{}, err
		}
		state.PendingApproval = nil
		state.ApprovalDecision = ""
		state.ApprovalDecisionReady = false
	}
	if call.Name == teamDispatchToolName {
		state.TeamForkBaseInput = nil
	}
	state = appendToolOutput(state, output)
	return a.nextToolTransition(ctx, state)
}

func (a *Agent) canBatchReadOnlyCall(ctx context.Context, state State, mode string, call model.OutputFunctionCall, baseCallID string) bool {
	switch call.Name {
	case askUserToolName, teamDispatchToolName, model.CategorySelectorName:
		return false
	}
	if !contains(state.VisibleTools, call.Name) {
		return false
	}
	if a.toolAvailability(ctx, state, mode, state.PlanMode, call.Name) != runtimepermission.ToolAvailable {
		return false
	}
	meta, ok := a.tools.ToolMetadata(call.Name)
	if !ok || !meta.ReadOnly {
		return false
	}
	if a.options.ToolReadOnly != nil && !a.options.ToolReadOnly(call.Name) {
		return false
	}
	if checker, ok := a.tools.(parallelApprovalPrechecker); ok {
		toolCtx := a.buildBusinessToolContext(ctx, state, baseCallID)
		return checker.CanExecuteWithoutApproval(toolCtx, call)
	}
	return true
}

func (a *Agent) executeReadOnlyBatch(ctx context.Context, info graph.CallInfo, state State, mode string) (graph.Transition[State], bool, error) {
	if state.ApprovalDecisionReady || len(state.PendingCalls)-state.PendingIndex < 2 {
		return graph.Transition[State]{}, false, nil
	}
	limit := defaultParallelToolConcurrency
	if state.Execution.MaxConcurrency > 0 && state.Execution.MaxConcurrency < limit {
		limit = state.Execution.MaxConcurrency
	}
	if limit < 2 {
		return graph.Transition[State]{}, false, nil
	}
	end := state.PendingIndex
	for end < len(state.PendingCalls) && a.canBatchReadOnlyCall(ctx, state, mode, state.PendingCalls[end], info.CallID) {
		end++
	}
	if end-state.PendingIndex < 2 {
		return graph.Transition[State]{}, false, nil
	}
	batch := state.PendingCalls[state.PendingIndex:end]
	outputs := make([]model.InputFunctionCallOutput, len(batch))
	errs := make([]error, len(batch))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, pendingCall := range batch {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, call model.OutputFunctionCall) {
			defer func() {
				<-sem
				wg.Done()
			}()
			// Scope invocation ID per parallel call to avoid StartToolInvocation collisions (C1/C4).
			invocationID := info.CallID + ":" + call.CallID
			outputs[idx], errs[idx] = a.executeBusinessTool(ctx, state, call, invocationID)
		}(i, pendingCall)
	}
	wg.Wait()
	for i := 0; i < len(batch); i++ {
		if errs[i] != nil {
			var approvalErr *runtimepermission.ApprovalRequiredError
			if errors.As(errs[i], &approvalErr) {
				var pathGrant *publictool.PathGrant
				if approvalErr.Request.PathGrant != nil {
					grant := *approvalErr.Request.PathGrant
					pathGrant = &grant
				}
				state.PendingApproval = &PendingToolApproval{
					CallID:                      batch[i].CallID,
					AgentID:                     approvalErr.Request.AgentID,
					Tool:                        approvalErr.Request.Tool,
					Arguments:                   append(json.RawMessage(nil), approvalErr.Request.Arguments...),
					PathGrant:                   pathGrant,
					AutoReviewReason:            approvalErr.Request.AutoReviewReason,
					Fingerprint:                 approvalErr.Request.Fingerprint,
					RequireExplicitConfirmation: approvalErr.Request.RequireExplicitConfirmation,
				}
				state.ApprovalDecision = ""
				state.ApprovalDecisionReady = false
				nextNode := toolNode
				if state.TeamBranch {
					nextNode = teamToolNode
				}
				return graph.Wait(state, ToolApprovalContinuation, nextNode), true, nil
			}
			var blocker *publictool.ExecutionBlockerError
			if errors.As(errs[i], &blocker) && state.NoInteractiveDecisions && !state.TeamBranch {
				return a.blockExecution(ctx, state, batch[i].CallID, blocker.Tool, blocker.Error()), true, nil
			}
			var suspendErr *publictool.SuspendError
			if errors.As(errs[i], &suspendErr) {
				return a.waitForExternalSuspend(state, batch[i], suspendErr), true, nil
			}
			return graph.Transition[State]{}, true, errs[i]
		}
		state = appendToolOutput(state, outputs[i])
	}
	state.PendingApproval = nil
	state.ApprovalDecision = ""
	state.ApprovalDecisionReady = false
	transition, err := a.nextToolTransition(ctx, state)
	return transition, true, err
}

func (a *Agent) replyWithoutToolCalls(ctx context.Context, state State, message string) (graph.Transition[State], error) {
	for index := state.PendingIndex; index < len(state.PendingCalls); index++ {
		call := state.PendingCalls[index]
		state = appendToolOutput(state, model.InputFunctionCallOutput{
			CallID: call.CallID, Output: model.NewToolOutputText(message),
		})
	}
	return a.nextToolTransition(ctx, state)
}

func (a *Agent) blockExecution(ctx context.Context, state State, callID, toolName, reason string) graph.Transition[State] {
	state.BlockerID = state.ExecutionID + ":" + callID
	state.BlockerTool = toolName
	state.BlockerReason = reason
	state.PendingCalls, state.VisibleTools = nil, nil
	if a.options.BlockerObserver != nil {
		a.options.BlockerObserver(ctx, state, state.BlockerID, state.BlockerTool)
	}
	return graph.Wait(state, ExecutionBlockerContinuation, toolNode)
}

func (a *Agent) waitForExternalSuspend(state State, call model.OutputFunctionCall, suspendErr *publictool.SuspendError) graph.Transition[State] {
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
		WaitID:   waitID,
		CallID:   call.CallID,
		AgentID:  state.AgentID,
		Tool:     call.Name,
		Kind:     suspendErr.Kind,
		Reason:   suspendErr.Reason,
		ResumeAt: resumeAtCopy,
		Metadata: metadataCopy,
	}
	state.ExternalWaitResult = nil
	state.ExternalWaitReady = false
	state.PendingApproval = nil
	state.ApprovalDecision = ""
	state.ApprovalDecisionReady = false
	nextNode := toolNode
	if state.TeamBranch {
		nextNode = teamToolNode
	}
	return graph.Wait(state, ExternalWaitContinuation, nextNode)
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

func appendToolOutput(state State, output model.InputFunctionCallOutput) State {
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

func (a *Agent) nextToolTransition(ctx context.Context, state State) (graph.Transition[State], error) {
	if state.PendingIndex < len(state.PendingCalls) {
		if state.TeamBranch {
			return graph.To(state, teamToolNode), nil
		}
		return graph.To(state, toolNode), nil
	}
	state.ToolRounds++
	state.PendingCalls = nil
	state.PendingIndex = 0
	state.VisibleTools = nil
	if !state.TeamBranch && a.options.LoadSteeringInputs != nil {
		inputs, err := a.options.LoadSteeringInputs(ctx, state.ExecutionID, false)
		if err != nil {
			return a.failTask(state, fmt.Errorf("load steering inputs after tool round: %w", err))
		}
		if len(inputs) > 0 {
			state.PendingSteeringInputs = inputs
			state.SteeringFinalizing = false
			return graph.To(state, modelNode), nil
		}
	}
	return a.nextModelTransition(state), nil
}
