package agentloop

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (a *Agent) handleModelResponse(ctx context.Context, state State, request model.ModelRequest, response *model.ModelResponse, visibleNames []string, compactionThreshold int64, serverCompactionRequested bool) (StepResult, error) {
	var err error
	if state.PromptCacheTurnState == "" && response.PromptCacheTurnState != "" {
		state.PromptCacheTurnState = response.PromptCacheTurnState
	}
	if measured := response.Usage.InputTokens; measured > state.LastInputTokens {
		state.LastInputTokens = measured
	}
	if serverCompactionRequested {
		if responseContainsCompaction(response.Output) {
			a.notifyCompaction(ContextCompactionEvent{Stage: "started", Mode: "server", BeforeTokens: model.EstimateInputTokens(request), Threshold: compactionThreshold})
			a.notifyCompaction(ContextCompactionEvent{Stage: "completed", Mode: "server", BeforeTokens: model.EstimateInputTokens(request), Threshold: compactionThreshold})
		} else if response.Usage.InputTokens >= compactionThreshold || response.Usage.InputTokens <= 0 && model.EstimateInputTokens(request) >= compactionThreshold {
			state.ServerCompactionFallback = true
			a.notifyCompaction(ContextCompactionEvent{
				Stage: "fallback", Mode: "server", BeforeTokens: response.Usage.InputTokens, Threshold: compactionThreshold,
				Error: errors.New("provider did not return a compaction state; local compaction will be used on the next request"),
			})
		}
	}

	if response.ProviderContext != nil && response.ProviderContext.Protocol != state.Protocol {
		return a.failTask(state, errors.New("provider returned continuation state for a different protocol"))
	}
	calls := responseFunctionCalls(response.Output)
	// Validate the entire batch before publishing the response or allowing effects.
	// An invocation receipt also includes round and position, so it cannot catch
	// a provider repeating the same call at a different position.
	if len(calls) > 0 {
		seen := maps.Clone(state.SeenCallIDs)
		if seen == nil {
			seen = make(map[string]bool, len(calls))
		}
		for _, call := range calls {
			if strings.TrimSpace(call.CallID) == "" {
				return a.failTask(state, errors.New("missing tool call ID"))
			}
			if seen[call.CallID] {
				return a.failTask(state, errors.New("duplicate tool call ID in execution"))
			}
			seen[call.CallID] = true
		}
		state.SeenCallIDs = seen
	}
	history, err := model.AppendResponseHistory(append([]model.InputItem(nil), state.History.Items...), response)
	if err != nil {
		return a.failTask(state, err)
	}
	state.History = pruneHistoryBeforeLatestCompaction(*model.NewResponseInputItems(history...))
	state.Transcript, err = appendTranscriptOutput(state.Transcript, response.Output)
	if err != nil {
		return a.failTask(state, err)
	}
	if response.ProviderContext != nil {
		publicResponse := *response
		publicResponse.ProviderContext = nil
		response = &publicResponse
	}
	if len(calls) == 0 {
		state.FinalResponse = response
		if a.options.LoadSteeringInputs != nil {
			inputs, loadErr := a.options.LoadSteeringInputs(ctx, state.ExecutionID, true)
			if loadErr != nil {
				return a.failTask(state, fmt.Errorf("load steering inputs before final response: %w", loadErr))
			}
			if len(inputs) > 0 {
				state.PendingSteeringInputs = inputs
				state.SteeringFinalizing = true
				return StepResult{State: state}, nil
			}
		}
		return a.finalizeResponse(ctx, state)
	}
	if state.MaxToolRounds > 0 && state.ToolRounds >= state.MaxToolRounds {
		for _, call := range calls {
			output := model.InputFunctionCallOutput{
				CallID: call.CallID,
				Output: model.NewToolOutputText("Skipped because the tool-call round limit was reached."),
			}
			state.History.Items = append(state.History.Items, output)
			state.Transcript.Items = append(state.Transcript.Items, output)
		}
		state.FinalResponse = response
		state.TaskError = fmt.Sprintf("%v: %d", model.ErrToolCallLimit, state.MaxToolRounds)
		return a.finishAgent(state)
	}
	state.PendingCalls = calls
	state.PendingIndex = 0
	// PendingBatchOutputs holds only reads validated against this response.
	state.VisibleTools = visibleNames
	a.startBackgroundCompaction(ctx, state, request, compactionThreshold, serverCompactionRequested)
	return StepResult{State: state}, nil
}

func (a *Agent) finalizeResponse(ctx context.Context, state State) (StepResult, error) {
	if len(a.options.BeforeFinalizeHooks) > 0 {
		identity := publictool.CallIdentityFromContext(ctx)
		for _, hook := range a.options.BeforeFinalizeHooks {
			if hook == nil {
				continue
			}
			decision, hookErr := hook.BeforeFinalize(ctx, ext.FinalizeInput{
				SessionID:   identity.SessionID,
				RunID:       state.RunID,
				ExecutionID: state.ExecutionID,
				AgentID:     state.AgentID,
				State:       cloneExtensionState(state.Extensions),
			})
			if hookErr != nil {
				return a.failTask(state, hookErr)
			}
			if len(decision.StateUpdates) > 0 {
				state.Extensions = mergeExtensionState(state.Extensions, decision.StateUpdates)
			}
			switch decision.Action {
			case ext.FinalizeInjectMessage:
				state.FinalResponse = nil
				ensureTranscript(&state)
				state.History.Items = append(state.History.Items, model.InputMessage{
					Role:    model.RoleDeveloper,
					Content: model.NewMessageText(decision.DeveloperMessage),
				})
				return a.continueModel(state), nil
			case ext.FinalizeSuspend:
				state.FinalResponse = nil
				state.PendingExternalWait = &PendingExternalWait{
					WaitID:   decision.WaitID,
					AgentID:  state.AgentID,
					Kind:     decision.WaitKind,
					Reason:   decision.WaitReason,
					ResumeAt: decision.WaitResumeAt,
					Metadata: decision.WaitMetadata,
				}
				return StepResult{State: state, Wait: ExternalWaitContinuation}, nil
			}
		}
	}
	return a.finishAgent(state)
}
