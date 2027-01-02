package main

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Only the read-only fixtures verified after every turn can serve as a
// recovery source. Never substitute a current file for a historical version.
func (p trialCompactor) recoverable(call model.InputFunctionCall, text string) bool {
	var args struct{ Path string }
	if call.Name != "read_file" || json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return false
	}
	name, err := safeRelativePath(args.Path)
	return err == nil && name == args.Path && !editableFixture(name) && p.sources[name] == text
}

func completedRead(out model.InputFunctionCallOutput) bool {
	return (out.Status == "" || out.Status == "completed") && (out.Outcome.Kind == "" || out.Outcome.Kind == model.OutcomeSuccess)
}

func (p trialCompactor) pruneOldText(request model.ModelRequest, plan contextengine.Plan) ([]model.InputItem, int64) {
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
		if !ok || !completedRead(out) ||
			out.Output.Text == nil || len(out.Output.Parts) > 0 || !p.recoverable(call, *out.Output.Text) {
			continue
		}
		text := *out.Output.Text
		// The paired call retains the exact path and range. Keep only
		// short landmarks instead of resending two pages on every request.
		limit := tool.OutputLimit{MaxBytes: 96, MaxLines: 1}
		first, _ := tool.TruncateOutput(text, limit, false)
		last, _ := tool.TruncateOutput(text, limit, true)
		const marker = "\n[Earlier read shortened. Use read_file on the same path for the lines you need.]\n"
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
