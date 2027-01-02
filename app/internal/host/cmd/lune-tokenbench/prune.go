package main

import (
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Only clip older file reads. Command logs, edits and failure evidence
// cannot be reconstructed by reading the current file.
func pruneOldText(request model.ModelRequest, plan contextengine.Plan) ([]model.InputItem, int64) {
	if len(plan.Prefix) > 0 || len(plan.Head) == 0 {
		return nil, 0
	}
	if _, _, err := contextengine.SummaryCuts(plan.Head, nil); err != nil {
		return nil, 0
	}
	var items []model.InputItem
	for _, target := range contextengine.SummaryTargets(plan.Head, 0, contextengine.LargeToolOutputTokens) {
		item := plan.Head[target.CallIndex]
		if raw, ok := item.(model.UnknownInputItem); ok {
			item, _ = model.DecodeInputItem(raw.Raw)
		}
		call, ok := item.(model.InputFunctionCall)
		out := plan.Head[target.Index].(model.InputFunctionCallOutput)
		if !ok || call.Name != "read_file" || (out.Outcome.Kind != "" && out.Outcome.Kind != model.OutcomeSuccess) ||
			out.Output.Text == nil || len(out.Output.Parts) > 0 {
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
		if items == nil {
			items = slices.Clone(request.Input.Items)
		}
		out.Output = model.NewToolOutputText(clipped)
		items[target.Index] = out
	}
	if items == nil {
		return nil, 0
	}
	request.Input = model.NewResponseInputItems(items...)
	after := modelruntime.EstimateInputTokens(request)
	if after >= plan.Before || after > min(plan.Target, plan.Hard) {
		return nil, 0
	}
	return items, after
}
