package agentloop

import (
	"context"
	"crypto/rand"
	"errors"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// An explicit checkpoint is one metered provider operation. Its normalized
// output replaces the submitted prefix only after validation.
func (a *Agent) compactWindow(ctx context.Context, runID string, request model.ModelRequest, d contextengine.Decision, before int64) (CompactionResult, error) {
	result := CompactionResult{Backend: "server", Strategy: "checkpoint", Before: before, Turns: d.Turns}
	if len(d.Head) == 0 {
		return result, errors.New("empty checkpoint input")
	}
	if _, _, err := contextengine.SummaryCuts(d.Head, nil); err != nil {
		return result, err
	}
	request.Input = model.NewResponseInputItems(d.Head...)
	compactor, ok := a.requester.(CompactionRequester)
	if !ok {
		return result, model.ErrCompactionUnsupported
	}
	affinity := SessionAffinity(runID, a.options.ID)
	if request.PromptCache == nil {
		request.PromptCache = &affinity
	}
	trace := modelruntime.RequestTrace{ID: "compact:" + rand.Text(), Attempt: 1}
	ctx = modelruntime.WithRequestTrace(modelruntime.WithUsagePurpose(ctx, modelruntime.UsagePurposeCompaction), trace)
	ctx, wire := a.options.CacheWire.WithAttempt(ctx, a.options.Logger, trace.ID, 1, string(modelruntime.UsagePurposeCompaction), affinity.ThreadID)
	effort := ""
	if request.Reasoning != nil {
		effort = request.Reasoning.Effort
	}
	wire.SetIdentity(a.options.Provider, request.Model, a.options.Protocol, effort)
	response, err := compactor.CompactResponse(ctx, request)
	wire.LogUsage(ctx, response)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, err
	}
	items, err := contextengine.Replacement(request, a.options.Protocol, response)
	if err != nil {
		return result, err
	}
	result.Items = append(items, d.Tail...)
	result.Compacted = true
	return result, nil
}
