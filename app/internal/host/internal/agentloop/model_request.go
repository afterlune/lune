package agentloop

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/transport"
	"github.com/afterlune/lune/app/internal/host/observe"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func (a *Agent) requestModel(ctx context.Context, stepID string, state State) (StepResult, error) {
	if len(state.PendingSteeringInputs) > 0 {
		// A batch may have committed some receipts before a later write
		// failed. Preserve the accepted prefix in the terminal transcript.
		failAcknowledgement := func(inputs []SteeringInput, err error) (StepResult, error) {
			updated, appendErr := appendSteeringInputs(state, inputs)
			return a.failTask(updated, errors.Join(err, appendErr))
		}
		accepted := state.PendingSteeringInputs
		if a.options.AcknowledgeSteeringInputs != nil {
			var err error
			accepted, err = a.options.AcknowledgeSteeringInputs(ctx, state.ExecutionID, accepted)
			if err != nil {
				return failAcknowledgement(accepted, fmt.Errorf("acknowledge steering inputs: %w", err))
			}
		}
		if len(accepted) == 0 && state.SteeringFinalizing && a.options.LoadSteeringInputs != nil {
			fresh, err := a.options.LoadSteeringInputs(ctx, state.ExecutionID, true)
			if err != nil {
				return a.failTask(state, fmt.Errorf("recheck steering inputs before final response: %w", err))
			}
			// Receipt replay looks up the IDs in the last checkpoint. Commit
			// replacement IDs before acknowledging their queue entries.
			state.PendingSteeringInputs = fresh
			if len(fresh) > 0 {
				return StepResult{State: state}, nil
			}
			state.SteeringFinalizing = false
			return a.finalizeResponse(ctx, state)
		}
		var appendErr error
		state, appendErr = appendSteeringInputs(state, accepted)
		if appendErr != nil {
			return a.failTask(state, appendErr)
		}
		state.PendingSteeringInputs = nil
		state.SteeringFinalizing = false
		state.FinalResponse = nil
		state.TaskError = ""
	}
	ensureTranscript(&state)
	loadProjectInstructions := !state.ProjectInstructionsReady && a.options.ProjectInstructionsForTask != nil
	if loadProjectInstructions {
		instructions, err := a.options.ProjectInstructionsForTask(ctx, state)
		if err != nil {
			return a.failTask(state, fmt.Errorf("load workspace project instructions: %w", err))
		}
		state.ProjectInstructions, _ = mergeProjectInstructions(state.ProjectInstructions, instructions)
		state.ProjectInstructionsReady = true
	}
	requestCtx := ctx
	cancelRequest := func() {}
	if state.Execution.ModelTimeout > 0 {
		requestTimeout := state.Execution.ModelTimeout * 9 / 10
		if requestTimeout <= 0 {
			requestTimeout = state.Execution.ModelTimeout
		}
		requestCtx, cancelRequest = context.WithTimeout(ctx, requestTimeout)
	}
	defer cancelRequest()
	usagePurpose := modelruntime.UsagePurposeMain
	requestCtx = modelruntime.WithUsagePurpose(requestCtx, usagePurpose)
	requester := a.requester
	if state.ModelProfile != "" && state.ModelProfile != a.options.Profile {
		return a.failTask(state, fmt.Errorf("model profile changed from %q to %q; the paused task remains pinned to its original profile", state.ModelProfile, a.options.Profile))
	}
	if state.Provider != "" && state.Provider != a.options.Provider || state.Model != "" && state.Model != a.options.Model {
		return a.failTask(state, errors.New("provider/model changed; the paused task remains pinned to its original profile"))
	}
	if state.Protocol == "" {
		state.Protocol = a.options.Protocol
		state.ServerCompaction = a.options.ServerCompaction
		state.Media = a.options.Media
	} else if state.Protocol != a.options.Protocol || state.ServerCompaction != a.options.ServerCompaction || state.Media != a.options.Media {
		return a.failTask(state, errors.New("provider protocol, media or compaction capability changed; the paused task remains pinned to its original configuration"))
	}
	if state.Transcript.Items == nil && state.Transcript.Text == nil {
		state.Transcript = *model.NewResponseInputItems(state.History.Items...)
	}
	permissionMode := a.permissionMode(state)
	view := a.requestView()
	state, request, visibleNames, promptCacheCapabilities, err := view.buildRequest(ctx, state, permissionMode)
	if err != nil {
		return a.failTask(state, err)
	}
	// Only charge previous input pressure to an unchanged request prefix.
	// The rolling usage view may refer to an entirely different history.
	before := request.Input
	trace, samePrefix := traceRequest(state, request, "", permissionMode)
	if !samePrefix {
		state.LastRequest.InputTokens, state.LastRequest.InputOverhead = 0, 0
	}
	state, request, compactionThreshold, serverCompactionRequested, err := view.preflight(requestCtx, state, request)
	if err != nil {
		if ctx.Err() != nil {
			return StepResult{}, ctx.Err()
		}
		return a.failOrPauseModel(ctx, state, fmt.Errorf("automatic context compaction: %w", err))
	}
	if state.ContextWindow > 0 {
		if err := contextengine.CheckBudget(request.Model, modelruntime.EstimateInputTokens(request), state.ContextWindow, state.ReserveOutputTokens); err != nil {
			return a.failTask(state, err)
		}
	}
	a.options.Logger.InfoContext(ctx, "agent model request started",
		"agent_id", state.AgentID,
		"provider", state.Provider,
		"model", request.Model,
		"model_override", state.ModelOverride,
		"reasoning_effort", state.ReasoningEffort,
		"request", state.ToolRounds+1,
		"tool_rounds_completed", state.ToolRounds,
		"discovered_categories", state.SelectedCategories,
		"visible_tools", visibleNames,
	)
	var streamToolErr error
	sendIndex := 0
	taskID := publictool.CallIdentityFromContext(ctx).TaskID
	sendRequest := func(request *model.ModelRequest) (*model.ModelResponse, error) {
		if promptCacheCapabilities.AppendOnlyTools {
			request.ToolChoice = appendOnlyToolChoice(request.Input, visibleNames)
		}
		if state.ContextWindow > 0 && a.options.MaxOutputTokens > 0 {
			// Derive this on every send, including after compaction changed the input.
			request.MaxOutputTokens = contextengine.FitOutput(state.ContextWindow, modelruntime.EstimateInputTokens(*request), state.LastRequest.InputOverhead, a.options.MaxOutputTokens)
		}

		request.PromptCache = requestPromptCacheHint(state, *request, promptCacheCapabilities)
		sendIndex++
		requestID := fmt.Sprintf("%s:%s:%d", state.ExecutionID, stepID, sendIndex)
		if taskID != "" {
			requestID = fmt.Sprintf("%s:%s:%s:%d", state.ExecutionID, stepID, taskID, sendIndex)
		}
		if request.Input != before || sendIndex > 1 {
			trace, _ = traceRequest(state, *request, requestID, permissionMode)
		}
		trace.ID = requestID
		var emit func(model.ModelStreamEvent) error
		if a.options.StreamObserverFor != nil || a.options.StreamObserver != nil {
			emit = func(event model.ModelStreamEvent) error {
				trace.Attempt = max(1, event.RequestAttempt)
				event.RequestID = requestID
				event.Purpose = string(usagePurpose)
				if a.options.StreamObserverFor != nil {
					streamState := state
					streamState.LastRequest = trace
					a.options.StreamObserverFor(streamState, event)
				} else {
					a.options.StreamObserver(event)
				}
				return nil
			}
		}
		var reader *readStream
		source := requester
		state.PendingReceipts = nil
		if streaming, ok := requester.(StreamingRequester); ok && a.canStreamReads(state) {
			snapshot := state
			snapshot.VisibleTools = visibleNames
			reader = &readStream{Requester: requester, stream: streaming, agent: a, state: snapshot}
			source = reader
			// sendModel also uses emit to select streaming when no UI is listening.
			if emit == nil {
				emit = func(model.ModelStreamEvent) error { return nil }
			}
		}
		spanCtx, modelSpan := observe.Start(modelruntime.WithRequestTrace(requestCtx, trace), a.options.Tracer, observe.SpanModelRequest,
			observe.String("execution_id", state.ExecutionID),
			observe.String("agent_id", state.AgentID),
			observe.String("request_id", requestID),
			observe.String("provider", state.Provider),
			observe.String("model", request.Model),
		)
		response, err := a.sendModel(spanCtx, state, source, *request, emit)
		if err != nil {
			modelSpan.SetStatus(observe.StatusError, "model_error")
		} else {
			modelSpan.SetStatus(observe.StatusOK, "")
		}
		modelSpan.End()
		if reader != nil && err == nil {
			for idx, out := range reader.outputs {
				state.bufferOutput(idx, out)
			}
			streamToolErr = reader.toolErr
		}
		return response, err
	}
	response, responseErr := sendRequest(&request)
	if serverCompactionRequested && requestCtx.Err() == nil && compactOptionUnsupported(responseErr) && !streamFailure(responseErr) {
		state.ServerCompactionFallback = true
		a.notifyCompaction(ContextCompactionEvent{
			Stage: "fallback", Mode: "server", BeforeTokens: modelruntime.EstimateInputTokens(request), Threshold: compactionThreshold,
			Error: errors.New("provider rejected context_management; switching this task to local compaction"),
		})
		request.ContextManagement = nil
		var compacted bool
		state, request, compacted, err = view.prepareCompaction(requestCtx, state, request, "threshold", false)
		_ = compacted
		if err != nil {
			if ctx.Err() != nil {
				return StepResult{}, ctx.Err()
			}
			return a.failOrPauseModel(ctx, state, fmt.Errorf("automatic context compaction: %w", err))
		}
		serverCompactionRequested = false
		response, responseErr = sendRequest(&request)
	}
	if responseErr != nil && modeltransport.IsContextWindowError(responseErr) && state.OverflowCompactions < 1 {
		// The provider rejected the request as too large: compact once with an
		// overflow budget, then retry the same request a single time.
		state.OverflowCompactions++
		if serverCompactionRequested {
			state.ServerCompactionFallback = true
			request.ContextManagement = nil
			serverCompactionRequested = false
		}
		var compacted bool
		var compactErr error
		state, request, compacted, compactErr = view.prepareCompaction(requestCtx, state, request, "overflow", true)
		if compactErr != nil {
			if ctx.Err() != nil {
				return StepResult{}, ctx.Err()
			}
			return a.failOrPauseModel(ctx, state, fmt.Errorf("context overflow recovery: %w", compactErr))
		}
		if compacted {
			response, responseErr = sendRequest(&request)
		}
	}
	if responseErr != nil {
		if response != nil && !response.Complete() && response.Status != "failed" {
			state.LastRequest = trace
			if text := modelruntime.ResponseText(response.Output); text != "" {
				partial, _ := publictool.TruncateOutput("[Incomplete model response]\n"+text, publictool.OutputLimit{MaxBytes: publictool.OutputMaxBytes}, false)
				start := len(state.Transcript.Items)
				state.Transcript.Items = append(state.Transcript.Items, model.InputMessage{Role: model.RoleAssistant, DisplayOnly: true, Status: "incomplete", Content: model.NewMessageText(partial)})
				state.recordOrigin(start, 1, "", "")
			}
		}
		a.options.Logger.ErrorContext(ctx, "agent model request failed",
			"agent_id", state.AgentID,
			"provider", state.Provider,
			"model", request.Model,
			"error", responseErr,
		)
		if serverCompactionRequested && (modelruntime.EstimateInputTokens(request) >= compactionThreshold || (state.LastRequest.InputTokens > 0 && state.LastRequest.InputTokens >= compactionThreshold)) {
			a.notifyCompaction(ContextCompactionEvent{Stage: "failed", Mode: "server", BeforeTokens: modelruntime.EstimateInputTokens(request), Threshold: compactionThreshold, Error: responseErr})
		}
		if errors.Is(responseErr, modelruntime.ErrTokenBudgetExceeded) {
			return StepResult{State: state, Wait: TokenBudgetContinuation}, nil
		}
		if ctx.Err() != nil {
			return StepResult{}, responseErr
		}
		return a.failOrPauseModel(ctx, state, responseErr)
	}
	if streamToolErr != nil {
		return StepResult{}, streamToolErr
	}
	if response == nil {
		return a.failOrPauseModel(ctx, state, errors.New("requester returned a nil response"))
	}

	trace.ReservationFloor = 0
	state.LastRequest = trace
	return a.handleModelResponse(ctx, state, request, response, visibleNames, compactionThreshold, serverCompactionRequested)
}

func (a *Agent) requestView() Agent {
	// Only freeze the read side. Calls and speculative reads still use live tools.
	view := *a
	if source, ok := a.tools.(interface {
		RequestCatalog() modelruntime.CategorizedToolCatalog
	}); ok {
		view.categorized = source.RequestCatalog()
		view.catalog = view.categorized
	}

	return view
}
