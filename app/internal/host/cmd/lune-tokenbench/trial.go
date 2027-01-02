package main

import (
	"context"
	"errors"
	"slices"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Both arms use the same extension slot, trigger and summarizer. The sole
// treatment is the opportunity to meet the target without a model call.
type trialCompactor struct {
	sources  map[string]string
	pressure bool
}

func (trialCompactor) Capabilities() []core.Capability { return []core.Capability{"local"} }

// Price the best possible early summary: the head and summarizable output
// bodies cost zero, but the current instructions, tools and exchanges stay.
// With no head the normal engine can also select smaller tool results.
func earlySummaryFits(req model.ModelRequest, plan contextengine.Plan) bool {
	if len(plan.Head) == 0 {
		return true
	}
	keep := slices.Concat(plan.Prefix, plan.Tail)
	for _, target := range contextengine.SummaryTargets(plan.Tail, len(plan.Prefix), contextengine.LargeToolOutputTokens) {
		out := keep[target.Index].(model.InputFunctionCallOutput)
		out.Output = model.NewToolOutputText("")
		keep[target.Index] = out
	}
	req.Input = model.NewResponseInputItems(keep...)
	return modelruntime.EstimateInputTokens(req) < plan.Target
}

func (p trialCompactor) Compact(ctx context.Context, in core.ContextCompactionRequest) (core.CompactionResult, error) {
	early := false
	if (p.pressure || p.sources != nil) && in.Reason == "threshold" && !in.Force {
		before := max(modelruntime.EstimateInputTokens(in.Request), in.MeasuredInputTokens)
		threshold := contextengine.Threshold(in.ContextWindow, in.ReserveOutputTokens, in.Ratio, before, false)
		if threshold > 0 && before >= threshold {
			plan, err := contextengine.PlanLocal(in.Request, in.ContextWindow-in.ReserveOutputTokens, before)
			if err != nil {
				return core.CompactionResult{}, err
			}
			early = p.pressure && before < contextengine.Threshold(in.ContextWindow, in.ReserveOutputTokens, 0, before, false)
			if early && !earlySummaryFits(in.Request, plan) {
				return core.CompactionResult{Before: before, Threshold: threshold, Backend: "local"}, ctx.Err()
			}
			if items, after := p.pruneOldText(in.Request, plan); items != nil {
				if err := ctx.Err(); err != nil {
					return core.CompactionResult{}, err
				}
				return core.CompactionResult{Items: items, Turns: plan.Turns, Before: before, After: after, Threshold: threshold, Backend: "local", Strategy: "prune", Compacted: true}, nil
			}
		}
	}
	// A cold summary may not fit while the next warm main request still
	// does. Only defer a denial before the first summary was dispatched.
	summarize := in.Summarize
	calls := 0
	if early {
		summarize = func(ctx context.Context, req model.ModelRequest) (string, error) {
			calls++
			return in.Summarize(ctx, req)
		}
	}
	result, err := agentloop.CompactHistory(ctx, in.Request, agentloop.CompactionOptions{
		ContextWindow: in.ContextWindow, ReserveOutputTokens: in.ReserveOutputTokens, Ratio: in.Ratio, MeasuredInputTokens: in.MeasuredInputTokens,
		Force: in.Force, Reason: in.Reason,
	}, summarize)
	if calls == 1 && errors.Is(err, errSummaryNotReserved) {
		return result, ctx.Err()
	}
	return result, err
}
