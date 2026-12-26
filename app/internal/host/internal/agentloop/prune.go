package agentloop

import (
	"slices"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Only completed exchanges in whole older turns are eligible. Keep the
// original snapshot for the ordinary summarizer if clipping is insufficient.
func pruneOldText(request model.ModelRequest, plan localCompactionPlan) ([]model.InputItem, int64) {
	if len(plan.preservePrefix) > 0 || len(plan.head) == 0 {
		return nil, 0
	}
	if _, _, err := summaryCuts(plan.head, nil); err != nil {
		return nil, 0
	}
	items := slices.Clone(request.Input.Items)
	changed := false
	for _, target := range summaryTargets(plan.head, 0, compactToolOutputTokens) {
		out := items[target.index].(model.InputFunctionCallOutput)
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
		items[target.index] = out
		changed = true
	}
	if !changed {
		return nil, 0
	}
	after := modelruntime.EstimateInputTokens(withInput(request, items))
	if after >= plan.before || after > min(plan.target, plan.hard) {
		return nil, 0
	}
	return items, after
}
