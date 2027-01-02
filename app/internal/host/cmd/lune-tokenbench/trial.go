package main

import (
	"context"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Both arms use the same extension slot, trigger and summarizer. The sole
// treatment is the opportunity to meet the target without a model call.
type trialCompactor struct{ sources map[string]string }

func (trialCompactor) Capabilities() []core.Capability { return []core.Capability{"local"} }

func (p trialCompactor) Compact(ctx context.Context, in core.ContextCompactionRequest) (core.CompactionResult, error) {
	if p.sources != nil && in.Reason == "threshold" && !in.Force {
		before := max(modelruntime.EstimateInputTokens(in.Request), in.MeasuredInputTokens)
		threshold := contextengine.Threshold(in.ContextWindow, in.ReserveOutputTokens, in.Ratio, before, false)
		if threshold > 0 && before >= threshold {
			plan, err := contextengine.PlanLocal(in.Request, in.ContextWindow-in.ReserveOutputTokens, before)
			if err != nil {
				return core.CompactionResult{}, err
			}
			if items, after := p.pruneOldText(in.Request, plan); items != nil {
				if err := ctx.Err(); err != nil {
					return core.CompactionResult{}, err
				}
				return core.CompactionResult{Items: items, Turns: plan.Turns, Before: before, After: after, Threshold: threshold, Backend: "local", Strategy: "prune", Compacted: true}, nil
			}
		}
	}
	return agentloop.CompactHistory(ctx, in.Request, agentloop.CompactionOptions{
		ContextWindow: in.ContextWindow, ReserveOutputTokens: in.ReserveOutputTokens, Ratio: in.Ratio, MeasuredInputTokens: in.MeasuredInputTokens,
		Force: in.Force, Reason: in.Reason,
	}, in.Summarize)
}
