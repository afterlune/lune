package core

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Compact reduces the model context with the same engine as automatic
// compaction: recent turns are kept verbatim, old tool outputs are pruned first,
// and only then is a structured summary requested. It returns the measured
// before/after estimates so hosts can report the result.
func (r *turnContext) Compact(ctx context.Context) (agentloop.CompactionResult, error) {
	if ctx == nil {
		return agentloop.CompactionResult{}, errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return agentloop.CompactionResult{}, err
	}
	if r.requester == nil {
		return agentloop.CompactionResult{}, errors.New("conversation compaction is unavailable")
	}
	if pending, err := r.HasPending(); err != nil {
		return agentloop.CompactionResult{}, errors.New("inspect pending task: " + err.Error())
	} else if pending {
		return agentloop.CompactionResult{}, errors.New("a task is paused in this session; continue it or start a new session before compacting")
	}

	history := r.ModelContextHistory()
	items := responseHistoryItems(history)
	hasCustomCompactor := r.agent != nil && r.agent.Compactor() != nil
	if hasCustomCompactor {
		if len(items) == 0 {
			return agentloop.CompactionResult{}, nil
		}
	} else {
		userTurns := 0
		for _, item := range items {
			if message, ok := item.(model.InputMessage); ok && message.Role == model.RoleUser {
				userTurns++
			}
		}
		if userTurns <= 1 {
			return agentloop.CompactionResult{}, nil
		}
	}

	ctx = modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction)
	request := model.ModelRequest{Model: r.modelName, Input: history}
	before := modelruntime.EstimateInputTokens(request)
	if r.taskOptions.ServerCompaction {
		remoteRequest := request
		remoteRequest.Instructions = "Compact this conversation into a context checkpoint for another LLM that will continue the task. Preserve the current goal, user constraints and preferences, decisions, unresolved work, important paths and IDs, and useful completed tool results. Return the compacted context for continued use. " + agentloop.HandoffRules
		response, err := r.requester.CompactResponse(ctx, remoteRequest)
		if err == nil {
			result, items, convertErr := serverCompactionResult(request, response)
			if convertErr != nil {
				return agentloop.CompactionResult{Before: before, Backend: "server"}, convertErr
			}
			r.historyMu.Lock()
			r.history = model.NewResponseInputItems(items...)
			r.taskOptions.Conversation.LastRequest = modelruntime.RequestTrace{Compacted: true}
			r.historyMu.Unlock()
			return result, nil
		}
		if ctx.Err() != nil {
			return agentloop.CompactionResult{Before: before, Backend: "server"}, ctx.Err()
		}
		if !errors.Is(err, model.ErrCompactionUnsupported) {
			return agentloop.CompactionResult{Before: before, Backend: "server"}, err
		}
		result, localErr := r.compactLocally(ctx, request)
		result.Fallback = true
		fallbackReason := err.Error()
		if result.FallbackReason != "" {
			fallbackReason += "; " + result.FallbackReason
		}
		result.FallbackReason = fallbackReason
		return result, localErr
	}
	return r.compactLocally(ctx, request)
}

func (r *turnContext) compactLocally(ctx context.Context, request model.ModelRequest) (agentloop.CompactionResult, error) {
	if r.agent != nil {
		request = r.agent.ManualCompactionRequest(ctx, r.RunID(), r.taskOptions, request)
	}
	options := agentloop.CompactionOptions{
		ContextWindow:       r.taskOptions.ContextWindow,
		ReserveOutputTokens: r.taskOptions.ReserveOutputTokens,
		Ratio:               r.taskOptions.AutoCompactThreshold,
		Force:               true,
		Reason:              "manual",
	}
	summarize := func(ctx context.Context, summaryRequest model.ModelRequest) (string, error) {
		if err := agentloop.PrepareSummary(&summaryRequest, options.ContextWindow, options.ReserveOutputTokens); err != nil {
			return "", err
		}
		ctx = modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction)
		var response *model.ModelResponse
		var err error
		if r.agent != nil {
			response, err = r.agent.RetryResponse(ctx, r.requester, summaryRequest)
		} else {
			response, err = r.requester.CreateResponse(ctx, summaryRequest)
		}
		if err != nil {
			return "", err
		}
		return agentloop.SummaryText(response)
	}

	var result agentloop.CompactionResult
	var err error
	if r.agent != nil && r.agent.Compactor() != nil {
		before := modelruntime.EstimateInputTokens(request)
		threshold := contextengine.Threshold(options.ContextWindow, options.ReserveOutputTokens, options.Ratio, before, true)
		result, err = r.agent.Compactor().Compact(ctx, agentloop.ContextCompactionRequest{
			Request:             request,
			ContextWindow:       options.ContextWindow,
			ReserveOutputTokens: options.ReserveOutputTokens,
			Ratio:               options.Ratio,
			HostContext:         r.taskOptions.Conversation.HostContext,
			Force:               true,
			Reason:              "manual",
			Summarize:           summarize,
		})
		result = agentloop.NormalizeCompactionResult(request, before, threshold, result)
	} else {
		result, err = agentloop.CompactHistory(ctx, request, options, summarize)
	}
	if err != nil {
		return result, err
	}
	if result.Compacted {
		r.historyMu.Lock()
		r.history = model.NewResponseInputItems(result.Items...)
		r.taskOptions.Conversation.LastRequest = modelruntime.RequestTrace{Compacted: true}
		r.historyMu.Unlock()
	}
	return result, nil
}

func serverCompactionResult(request model.ModelRequest, response *model.ModelResponse) (agentloop.CompactionResult, []model.InputItem, error) {
	before := modelruntime.EstimateInputTokens(request)
	result := agentloop.CompactionResult{Before: before, Backend: "server", Mode: "compact"}
	if response == nil {
		return result, nil, errors.New("provider returned no compacted response")
	}
	if !response.Complete() {
		return result, nil, errors.New("incomplete provider compaction response")
	}
	items := make([]model.InputItem, 0, len(response.Output))
	hasCompactionState := false
	for _, output := range response.Output {
		if _, ok := output.(model.OutputCompaction); ok {
			hasCompactionState = true
		}
		encoded, err := json.Marshal(output)
		if err != nil {
			return result, nil, err
		}
		items = append(items, model.UnknownInputItem{Raw: encoded})
	}
	if !hasCompactionState {
		return result, nil, errors.New("provider compact response did not contain a compaction state item")
	}
	result.Items = items
	result.After = modelruntime.EstimateInputTokens(withHistory(request, items))
	result.Turns = max(0, userTurnCount(request.Input)-userTurnCount(model.NewResponseInputItems(items...)))
	result.Compacted = true
	return result, items, nil
}

func withHistory(request model.ModelRequest, items []model.InputItem) model.ModelRequest {
	request.Input = model.NewResponseInputItems(items...)
	return request
}

func userTurnCount(input *model.ResponseInput) int {
	if input == nil {
		return 0
	}
	count := 0
	for _, item := range input.Items {
		message, ok := item.(model.InputMessage)
		if ok && message.Role == model.RoleUser {
			count++
		}
	}
	return count
}
