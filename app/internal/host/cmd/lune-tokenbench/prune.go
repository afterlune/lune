package main

import (
	"encoding/json"
	"fmt"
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
	var args struct {
		Path  string
		Start *int `json:"start_line"`
		Limit *int
	}
	if call.Name != "read_file" || json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return false
	}
	name, err := safeRelativePath(args.Path)
	source, ok := p.sources[name]
	if err != nil || name != args.Path || editableFixture(name) || !ok || text == "" {
		return false
	}
	start := 1
	if args.Start != nil {
		start = *args.Start
	}
	if start < 1 || args.Limit != nil && *args.Limit < 1 {
		return false
	}
	// Imported reads contain raw file text. Tool pages carry line numbers
	// and a continuation footer. Verify every returned line and the footer
	// against the immutable source; never consult the current workspace.
	if text == source {
		return start == 1 && (args.Limit == nil || strings.Count(strings.TrimSuffix(text, "\n"), "\n") < *args.Limit)
	}
	next := start
	for n := 1; n < start; n++ {
		_, rest, ok := strings.Cut(source, "\n")
		if !ok {
			return false
		}
		source = rest
	}
	for source != "" && !strings.HasPrefix(text, "\n[") {
		line, rest, newline := strings.Cut(source, "\n")
		if newline {
			line = strings.TrimSuffix(line, "\r")
		}
		text, ok = strings.CutPrefix(text, fmt.Sprintf("%d | %s\n", next, line))
		if !ok {
			return false
		}
		source = rest
		next++
	}
	return next > start && (args.Limit == nil || next-start <= *args.Limit) &&
		text == fmt.Sprintf("\n[next_start_line=%d; more=%t; line_truncated=false]", next, source != "")
}

func completedRead(out model.InputFunctionCallOutput) bool {
	return (out.Status == "" || out.Status == "completed") && (out.Outcome.Kind == "" || out.Outcome.Kind == model.OutcomeSuccess)
}

func (p trialCompactor) pruneOldText(request model.ModelRequest, plan contextengine.Plan) ([]model.InputItem, int64) {
	if p.sources == nil || len(plan.Head) == 0 {
		return nil, 0
	}
	if _, _, err := contextengine.SummaryCuts(plan.Head, nil); err != nil {
		return nil, 0
	}
	var items []model.InputItem
	// Start at the newest eligible exchange, retaining the longest possible
	// cache prefix. Only the completed head of an intra-turn split is eligible.
	targets := contextengine.SummaryTargets(plan.Head, len(plan.Prefix), contextengine.LargeToolOutputTokens)
	for _, target := range slices.Backward(targets) {
		item := request.Input.Items[target.CallIndex]
		if raw, ok := item.(model.UnknownInputItem); ok {
			item, _ = model.DecodeInputItem(raw.Raw)
		}
		call, ok := item.(model.InputFunctionCall)
		out := request.Input.Items[target.Index].(model.InputFunctionCallOutput)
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
		request.Input = model.NewResponseInputItems(items...)
		if after := modelruntime.EstimateInputTokens(request); after < plan.Before && after <= min(plan.Target, plan.Hard) {
			return items, after
		}
	}
	return nil, 0
}
