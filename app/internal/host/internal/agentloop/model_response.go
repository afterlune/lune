package agentloop

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func (a *Agent) handleModelResponse(ctx context.Context, state State, request model.ModelRequest, response *model.ModelResponse, visibleNames []string, compactionThreshold int64, serverCompactionRequested bool) (StepResult, error) {
	var err error
	if request.PromptCache != nil && request.PromptCache.ThreadID != "" && state.PromptCacheTurnState == "" {
		state.PromptCacheTurnState = response.PromptCacheTurnState
	}
	if measured := response.Usage.InputTokens; measured > 0 && state.ContextWindow > 0 && measured <= state.ContextWindow {
		// Keep only the last measured undercount within this pinned task.
		// Cached input is already included in normalized input usage.
		state.InputOverhead = max(0, measured-modelruntime.EstimateInputTokens(request))
	}
	if measured := response.Usage.InputTokens; measured > state.LastInputTokens {
		state.LastInputTokens = measured
	}
	if serverCompactionRequested {
		if responseContainsCompaction(response.Output) {
			state.InputOverhead = 0
			state.LastInputTokens = 0
			a.notifyCompaction(ContextCompactionEvent{Stage: "started", Mode: "server", BeforeTokens: modelruntime.EstimateInputTokens(request), Threshold: compactionThreshold})
			a.notifyCompaction(ContextCompactionEvent{Stage: "completed", Mode: "server", BeforeTokens: modelruntime.EstimateInputTokens(request), Threshold: compactionThreshold})
		} else if response.Usage.InputTokens >= compactionThreshold || response.Usage.InputTokens <= 0 && modelruntime.EstimateInputTokens(request) >= compactionThreshold {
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
	state.confirmDeliveries(request.Input)
	calls := modelruntime.FunctionCalls(response.Output)
	// Validate the entire batch before publishing the response or allowing effects.
	// An invocation receipt also includes round and position, so it cannot catch
	// a provider repeating the same call at a different position.
	if len(calls) > 0 {
		ids := make([]string, len(calls))
		for i, call := range calls {
			ids[i] = call.CallID
		}
		seen, err := lune.AcceptCallIDs(state.SeenCallIDs, ids)
		if err != nil {
			return a.failTask(state, err)
		}
		state.SeenCallIDs = seen
	}
	history, err := modelruntime.AppendResponseHistory(append([]model.InputItem(nil), state.History.Items...), response)
	if err != nil {
		return a.failTask(state, err)
	}
	state.History = modelruntime.PruneHistoryBeforeLatestCompaction(*model.NewResponseInputItems(history...))
	if len(state.History.Items) != len(history) {
		state.prefix.Context.Count = 0
	}
	start := len(state.Transcript.Items)
	state.Transcript, err = appendTranscriptOutput(state.Transcript, response.Output)
	if err != nil {
		return a.failTask(state, err)
	}
	state.recordOrigin(start, len(state.Transcript.Items)-start, "", "")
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
	state.Batch = lune.Batch[model.OutputFunctionCall]{PendingCalls: calls}
	if state.MaxToolRounds > 0 && state.ToolRounds >= state.MaxToolRounds {
		for i := range calls {
			state.skipCall(i, "Skipped because the tool-call round limit was reached.")
		}
		state = a.consumeCachedOutputs(ctx, state)
		state.clearBatch()
		state.FinalResponse = response
		state.TaskError = fmt.Sprintf("maximum tool-call rounds reached: %d", state.MaxToolRounds)
		return a.finishAgent(state)
	}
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

// Pending observations belong to the most recent batch. Older calls may
// have the same ID even when the newest result was omitted or summarized.
func (state *State) confirmDeliveries(input *model.ResponseInput) {
	if len(state.Private.Pending) == 0 {
		return
	}
	if input != nil {
		for i := len(input.Items) - 1; i >= 0 && len(state.Private.Pending) > 0; i-- {
			item := input.Items[i]
			if id, output := modelruntime.ToolBoundary(item); id != "" && !output {
				break
			}
			if out, ok := item.(model.InputFunctionCallOutput); ok && out.Output.Text != nil {
				state.Private.Delivered(out.CallID, *out.Output.Text)
			}
		}
	}
	state.Private.Pending = nil
}
