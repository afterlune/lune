package core

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Compact replaces only the model context. An explicit provider trigger
// summarizes the whole window, while local compaction keeps a recent tail.
func (r *turnContext) Compact(ctx context.Context) (agentloop.CompactionResult, error) {
	if ctx == nil {
		return agentloop.CompactionResult{}, errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return agentloop.CompactionResult{}, err
	}
	if r.requester == nil || r.agent == nil {
		return agentloop.CompactionResult{}, errors.New("conversation compaction is unavailable")
	}
	if pending, err := r.HasPending(); err != nil {
		return agentloop.CompactionResult{}, errors.New("inspect pending task: " + err.Error())
	} else if pending {
		return agentloop.CompactionResult{}, errors.New("a task is paused in this session; continue it or start a new session before compacting")
	}

	result, err := r.agent.CompactManual(ctx, r.RunID(), r.taskOptions, model.ModelRequest{Model: r.modelName, Input: r.ModelContextHistory()})
	if err == nil && result.Compacted {
		r.historyMu.Lock()
		defer r.historyMu.Unlock()
		r.history = model.NewResponseInputItems(result.Items...)
		r.taskOptions.Conversation.LastRequest = modelruntime.RequestTrace{Compacted: true}
	}
	return result, err
}
