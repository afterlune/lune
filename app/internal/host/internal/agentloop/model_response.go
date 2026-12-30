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
	state.LastRequest.Compacted = responseContainsCompaction(response.Output)
	if measured := response.Usage.InputTokens; measured > 0 && !state.LastRequest.Compacted {
		state.LastRequest.InputTokens = measured
		if state.ContextWindow > 0 && measured <= state.ContextWindow {
			state.LastRequest.InputOverhead = max(0, measured-modelruntime.EstimateInputTokens(request))
		}
	}
	if serverCompactionRequested {
		if state.LastRequest.Compacted {
			a.notifyCompaction(ContextCompactionEvent{Stage: "started", Backend: "server", BeforeTokens: modelruntime.EstimateInputTokens(request), Threshold: compactionThreshold})
		} else if response.Usage.InputTokens >= compactionThreshold || response.Usage.InputTokens <= 0 && modelruntime.EstimateInputTokens(request) >= compactionThreshold {
			state.Compaction.InlineMinimum = 0
			a.notifyCompaction(ContextCompactionEvent{
				Stage: "fallback", Backend: "server", BeforeTokens: response.Usage.InputTokens, Threshold: compactionThreshold,
				Error: errors.New("provider did not return a compaction state"),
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
	state.History = *model.NewResponseInputItems(history...)
	// Only a new inline checkpoint supersedes earlier inputs. A standalone
	// compact response can retain canonical items before its checkpoint.
	if state.LastRequest.Compacted {
		state.History = modelruntime.PruneHistoryBeforeLatestCompaction(state.History)
	}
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
	if state.LastRequest.Compacted {
		after := modelruntime.EstimateInputTokens(withInput(request, state.History.Items))
		state.LastRequest.Compaction = &modelruntime.CompactionSnapshot{Execution: state.ExecutionID, Tokens: after, Backend: "server", Strategy: "inline"}
		if serverCompactionRequested {
			a.notifyCompaction(ContextCompactionEvent{Stage: "completed", Backend: "server", Strategy: "inline", BeforeTokens: modelruntime.EstimateInputTokens(request), AfterTokens: after, Threshold: compactionThreshold})
		}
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
