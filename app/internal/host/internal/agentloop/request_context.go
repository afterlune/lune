package agentloop

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
)

// buildRequest uses one catalog snapshot for declarations, visibility and
// contributor instructions. All compaction retries share that snapshot.
func (view *Agent) buildRequest(ctx context.Context, state State, permissionMode string) (State, model.ModelRequest, []string, model.PromptCacheCapabilities, error) {
	activeModel := state.ModelOverride
	if activeModel == "" {
		activeModel = state.Model
	}
	if activeModel == "" {
		activeModel = view.options.Model
	}
	promptCacheCapabilities := view.cacheCapabilities(activeModel)
	if !promptCacheCapabilities.SessionAffinity {
		state.PromptCacheTurnState = ""
	}
	state.AppendOnlyTools = promptCacheCapabilities.AppendOnlyTools
	topLevelTools, visibleNames, err := view.requestTools(ctx, state, permissionMode, promptCacheCapabilities.AppendOnlyTools)
	if err != nil {
		return state, model.ModelRequest{}, nil, promptCacheCapabilities, err
	}
	request := model.ModelRequest{
		Model:    activeModel,
		Tools:    topLevelTools,
		FastMode: state.FastMode,
	}
	if state.ResponseText != nil {
		request.Text = cloneResponseText(state.ResponseText)
	}
	if state.ReasoningEffort != "" {
		request.Reasoning = &model.ReasoningConfig{Effort: state.ReasoningEffort}
	}
	var systemPrompt string
	state, systemPrompt, err = view.prepareHostContext(ctx, state, permissionMode, visibleNames)
	if err != nil {
		return state, model.ModelRequest{}, nil, promptCacheCapabilities, fmt.Errorf("build runtime context: %w", err)
	}
	if promptCacheCapabilities.AppendOnlyTools {
		view.ensureToolAdditions(ctx, &state, permissionMode)
	}
	request.Input = contextengine.ForModel(model.NewResponseInputItems(state.History.Items...), nil)
	request.Instructions = systemPrompt
	request.PromptCache = requestPromptCacheHint(state, request, promptCacheCapabilities)

	return state, request, visibleNames, promptCacheCapabilities, nil
}

// preflight selects one of local, server or deferred compaction before a
// request. A server cannot compact input that exceeds its initial window.
func (view *Agent) preflight(ctx context.Context, state State, request model.ModelRequest) (State, model.ModelRequest, int64, bool, error) {
	if !state.AutoCompact {
		return state, request, 0, false, nil
	}
	threshold := contextengine.Threshold(state.ContextWindow, state.ReserveOutputTokens, state.AutoCompactThreshold, 0, false)
	if state.ContextWindow > 0 && threshold <= 0 {
		return state, request, 0, false, errors.New("automatic compaction has no available input-token budget")
	}
	state, request, _, err := view.prepareCompaction(ctx, state, request, "threshold", false)
	return state, request, threshold, len(request.ContextManagement) > 0, err
}
