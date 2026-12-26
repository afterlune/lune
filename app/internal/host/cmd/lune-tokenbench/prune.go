package main

import (
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Only completed exchanges in whole older turns are eligible. Keep the
// original snapshot for the ordinary summarizer if clipping is insufficient.
func pruneOldText(request model.ModelRequest, plan contextengine.Plan) ([]model.InputItem, int64) {
	if len(plan.Prefix) > 0 || len(plan.Head) == 0 {
		return nil, 0
	}
	if _, _, err := contextengine.SummaryCuts(plan.Head, nil); err != nil {
		return nil, 0
	}
	items := slices.Clone(request.Input.Items)
	changed := false
	for _, target := range contextengine.SummaryTargets(plan.Head, 0, contextengine.LargeToolOutputTokens) {
		out := items[target.Index].(model.InputFunctionCallOutput)
		if out.Output.Text == nil || len(out.Output.Parts) > 0 {
			continue
		}
		text := *out.Output.Text
		limit := tool.OutputLimit{MaxBytes: 1024}
		first, _ := tool.TruncateOutput(text, limit, false)
		last, _ := tool.TruncateOutput(text, limit, true)
		const marker = "\n[Middle of earlier tool output omitted]\n"
		clipped := strings.TrimSuffix(first, "\n") + marker + last
		if len(clipped) >= len(text) {
			continue
		}
		out.Output = model.NewToolOutputText(clipped)
		items[target.Index] = out
		changed = true
	}
	if !changed {
		return nil, 0
	}
	request.Input = model.NewResponseInputItems(items...)
	after := modelruntime.EstimateInputTokens(request)
	if after >= plan.Before || after > min(plan.Target, plan.Hard) {
		return nil, 0
	}
	return items, after
}
