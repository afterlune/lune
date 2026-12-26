package main

import (
	"context"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
)

// Both arms use the same extension slot, trigger and summarizer. The sole
// treatment is the opportunity to meet the target without a model call.
type trialCompactor struct{ prune bool }

func (trialCompactor) Capabilities() []core.Capability { return []core.Capability{"local"} }

func (p trialCompactor) Compact(ctx context.Context, in core.ContextCompactionRequest) (core.CompactionResult, error) {
	return agentloop.CompactHistory(ctx, in.Request, agentloop.CompactionOptions{
		ContextWindow: in.ContextWindow, ReserveOutputTokens: in.ReserveOutputTokens, Ratio: in.Ratio, MeasuredInputTokens: in.MeasuredInputTokens,
		Force: in.Force, Reason: in.Reason, PruneOldText: p.prune,
	}, in.Summarize)
}
