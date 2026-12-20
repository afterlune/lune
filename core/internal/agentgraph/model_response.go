package agentgraph

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
)

func (a *Agent) handleModelResponse(ctx context.Context, state State, request model.ModelRequest, response *model.ModelResponse, visibleNames []string, compactionThreshold int64, serverCompactionRequested bool) (graph.Transition[State], error) {
	var err error
	if state.PromptCacheTurnState == "" && response.PromptCacheTurnState != "" {
		state.PromptCacheTurnState = response.PromptCacheTurnState
	}
	clearTeamForkBase(&state)
	if measured := response.Usage.InputTokens; measured > state.LastInputTokens {
		state.LastInputTokens = measured
	}
	if a.options.Team != nil && request.Input != nil {
		for _, call := range responseFunctionCalls(response.Output) {
			if call.Name == teamDispatchToolName {
				state.TeamForkBaseInput = cloneResponseInput(request.Input)
				state.TeamForkBaseCache = teamCacheIdentity{
					Provider: state.Provider, Protocol: state.Protocol, Model: request.Model,
				}
				if request.PromptCache != nil {
					state.TeamForkBaseCache.Key = request.PromptCache.Key
				}
				break
			}
		}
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
	history, err := model.AppendResponseHistory(append([]model.InputItem(nil), state.History.Items...), response)
	if err != nil {
		return a.failTask(state, err)
	}
	state.History = pruneHistoryBeforeLatestCompaction(*model.NewResponseInputItems(history...))
	if responseContainsCompaction(response.Output) {
		state.TeamForked = false
		state.TeamForkPrefixItems = 0
	}
	state.Transcript, err = appendTranscriptOutput(state.Transcript, response.Output)
	if err != nil {
		return a.failTask(state, err)
	}
	if response.ProviderContext != nil {
		publicResponse := *response
		publicResponse.ProviderContext = nil
		response = &publicResponse
	}
	calls := responseFunctionCalls(response.Output)
	if len(calls) == 0 {
		state.FinalResponse = response
		if state.TeamBranch {
			state.CommandFinalizeAttempts = 0
			return a.finishAgent(state)
		}
		activeCommands := a.options.ActiveCommands != nil && a.options.ActiveCommands(state)
		if a.options.LoadSteeringInputs != nil {
			inputs, loadErr := a.options.LoadSteeringInputs(ctx, state.ExecutionID, !activeCommands)
			if loadErr != nil {
				return a.failTask(state, fmt.Errorf("load steering inputs before final response: %w", loadErr))
			}
			if len(inputs) > 0 {
				state.PendingSteeringInputs = inputs
				state.SteeringFinalizing = !activeCommands
				return graph.To(state, modelNode), nil
			}
		}
		if activeCommands {
			return a.deferCommandCompletion(ctx, state)
		}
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
					return a.nextModelTransition(state), nil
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
					return graph.Wait(state, ExternalWaitContinuation), nil
				}
			}
		}
		state.CommandFinalizeAttempts = 0
		return a.finishAgent(state)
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
		if state.TeamBranch {
			return a.finishAgent(state)
		}
		return a.finishAgent(state)
	}
	state.CommandFinalizeAttempts = 0
	state.RoundInvocationIDs = true
	state.PendingCalls = calls
	state.PendingIndex = 0
	// PendingBatchOutputs holds only reads validated against this response.
	state.VisibleTools = visibleNames
	if state.TeamBranch {
		return graph.To(state, teamToolNode), nil
	}
	a.startBackgroundCompaction(ctx, state, request, compactionThreshold, serverCompactionRequested)
	return graph.To(state, toolNode), nil
}
