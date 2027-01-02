package contextengine

import (
	"errors"
	"slices"
	"sort"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

const (
	LargeToolOutputTokens = int64(4096)
	minTailTokens         = int64(4096)
	tailRatio             = 0.20
	tailWindowRatio       = 0.16
)

// Plan partitions a snapshot into read-only views. Prefix is nonempty only
// when splitting a single long user turn. Hard is the available input budget.
type Plan struct {
	Prefix, Head, Tail   []model.InputItem
	Turns                int
	Before, Hard, Target int64
}

// PlanLocal splits history into a summarized head and a recent tail.
// Retain recent whole turns when possible. For one long turn keep its
// opening instructions and use only complete exchanges as split points.
func PlanLocal(request model.ModelRequest, usable, before int64) (Plan, error) {
	var items []model.InputItem
	if request.Input != nil {
		items = request.Input.Items
	}
	if len(items) == 0 {
		return Plan{}, errors.New("no conversation history can be compacted")
	}
	if before <= 0 {
		before = modelruntime.EstimateInputTokens(request)
	}
	userStarts := make([]int, 0, len(items))
	for index, item := range items {
		message, ok := item.(model.InputMessage)
		if ok && message.Role == model.RoleUser {
			userStarts = append(userStarts, index)
		}
	}
	if len(userStarts) == 0 {
		return Plan{}, errors.New("conversation has no user turn to preserve")
	}
	tailBudget := min(usable, max(minTailTokens, min(
		int64(float64(before)*tailRatio),
		int64(float64(usable)*tailWindowRatio),
	)))
	cut := userStarts[len(userStarts)-1]
	tailTokens := RangeTokens(items[cut:])
	for index := len(userStarts) - 2; index >= 0 && tailTokens < tailBudget; index-- {
		candidate := userStarts[index]
		if candidate == 0 {
			break
		}
		added := RangeTokens(items[candidate:cut])
		if tailTokens+added >= tailBudget {
			break
		}
		cut, tailTokens = candidate, tailTokens+added
	}
	plan := Plan{Head: items[:cut:cut], Tail: items[cut:], Before: before, Hard: usable, Target: max(1, before/2)}
	if cut == 0 && (tailTokens > tailBudget || before > usable || len(items) > 3) {
		if prefix, head, tail, ok := planIntraTurnSplit(items, userStarts[len(userStarts)-1], tailBudget); ok {
			plan.Prefix, plan.Head, plan.Tail, plan.Turns = prefix, head, tail, 1
			return plan, nil
		}
	}
	for _, start := range userStarts {
		if start < cut {
			plan.Turns++
		}
	}
	return plan, nil
}

// planIntraTurnSplit finds safe completed tool-exchange boundaries inside a
// single long user turn so older completed steps can be summarized without
// breaking any open call_id pairs or losing the leading user message.
func planIntraTurnSplit(items []model.InputItem, userStart int, tailBudget int64) (preservePrefix, head, tail []model.InputItem, ok bool) {
	if userStart < 0 || userStart+2 >= len(items) {
		return nil, nil, nil, false
	}
	start := userStart + 1
	cuts, _, err := SummaryCuts(items[start:], nil)
	if err != nil {
		return nil, nil, nil, false
	}
	intraCut := len(items)
	var tokens int64
	for idx := len(cuts) - 1; idx >= 0; idx-- {
		candidate := start + cuts[idx]
		if candidate >= len(items) {
			continue
		}
		tokens += RangeTokens(items[candidate:intraCut])
		if intraCut < len(items) && tokens > tailBudget {
			break
		}
		intraCut = candidate
	}
	preservePrefix = items[: userStart+1 : userStart+1]
	head = items[userStart+1 : intraCut : intraCut]
	tail = items[intraCut:]
	if len(head) == 0 || len(tail) == 0 {
		return nil, nil, nil, false
	}
	return preservePrefix, head, tail, true
}

func RangeTokens(items []model.InputItem) int64 {
	return modelruntime.EstimateInputTokens(model.ModelRequest{Input: &model.ResponseInput{Items: items}})
}

// SummaryTarget identifies one paired output by its position in the
// snapshot. Its provider ID can recur across different executions.
type SummaryTarget struct {
	CallIndex int
	Index     int
	ID        string
}

func SummaryTargets(items []model.InputItem, offset int, minTokens int64) []SummaryTarget {
	open := make(map[string]int)
	var targets []SummaryTarget
	for i, item := range items {
		if id := modelruntime.FunctionCallID(item); id != "" {
			open[id] = offset + i
			continue
		}
		out, ok := item.(model.InputFunctionCallOutput)
		if !ok {
			continue
		}
		call, paired := open[out.CallID]
		if !paired {
			continue
		}
		delete(open, out.CallID)
		if (out.Status == "" || out.Status == "completed") && hasToolOutputContent(out.Output) && modelruntime.EstimateInputItemTokens(item) >= minTokens {
			targets = append(targets, SummaryTarget{CallIndex: call, Index: offset + i, ID: out.CallID})
		}
	}
	return targets
}

func hasToolOutputContent(output model.ToolOutput) bool {
	if output.Text != nil && *output.Text != "" {
		return true
	}
	for _, part := range output.Parts {
		switch value := part.(type) {
		case model.InputText:
			if value.Text != "" {
				return true
			}
		case model.OutputText:
			if value.Text != "" {
				return true
			}
		case model.ReasoningText:
			if value.Text != "" {
				return true
			}
		case model.InputImage, model.InputAudio, model.InputVideo:
			return true
		}
	}
	return false
}

// SummaryView is a copy-on-write view for summary requests. Each extra cut
// maps back to a boundary between outputs in the unmodified history.
type SummaryView struct {
	Items      []model.InputItem
	Cuts       []int
	sourceEnds map[int]int
}

// SourceEnd maps an exclusive cut back to the original snapshot.
func (v SummaryView) SourceEnd(end int) int {
	if original, ok := v.sourceEnds[end]; ok {
		return original
	}
	return end
}

// Preflight validates tool exchanges before issuing a summary for an earlier
// prefix. Ordinary messages are governed by Fit. A later handoff may reduce
// available space further, so every actual request must still be checked.
func (v *SummaryView) Preflight(start int, fits, fragmentable func(int, int) bool) error {
	for i := 0; i < len(v.Cuts); i++ {
		end := v.Cuts[i]
		if end <= start {
			continue
		}
		if _, output := modelruntime.ToolBoundary(v.Items[end-1]); output && !fits(start, end) {
			if split := v.splitParallel(start, end); len(split) > 0 {
				v.Cuts = slices.Replace(v.Cuts, i, i+1, split...)
				i--
				continue
			}
			if !fragmentable(start, end) {
				return errSummaryExchange
			}
		}
		start = end
	}
	return nil
}

// Fit selects a safe batch end. fits includes the running handoff only for
// a span beginning at start. The next exchange can then be checked alone.
// fragment may include a fitting prefix with the first slice of an
// otherwise indivisible text result.
func (v *SummaryView) Fit(start, end int, fits, fragment func(from, to int) bool) (int, error) {
	for len(v.Cuts) > 0 && v.Cuts[0] <= start {
		v.Cuts = v.Cuts[1:]
	}
	for {
		next := sort.Search(len(v.Cuts), func(i int) bool {
			return v.Cuts[i] > end || !fits(start, v.Cuts[i])
		})
		from := start
		if next > 0 {
			from = v.Cuts[next-1]
		}
		// Refine only a parallel group that cannot fit by itself. Do this
		// before sending the prefix so it can travel with the first pair.
		var split []int
		if next < len(v.Cuts) && v.Cuts[next] <= end {
			to := v.Cuts[next]
			if to-from >= 2 && (next == 0 || !fits(from, to)) {
				split = v.splitParallel(from, to)
				if len(split) == 0 && fragment(from, to) {
					return to, nil
				}
			}
		}
		if len(split) > 0 {
			v.Cuts = slices.Replace(v.Cuts, next, next+1, split...)
			continue
		}
		if next == 0 {
			return 0, errSummaryExchange
		}
		// Prefer a whole turn. The leading instructions belong with
		// the first user message and don't warrant a separate request.
		if from < end {
			first := start
			for first < from {
				msg, ok := v.Items[first].(model.InputMessage)
				if !ok || msg.Role != model.RoleDeveloper && msg.Role != model.RoleSystem {
					break
				}
				first++
			}
			for i := next - 1; i >= 0 && v.Cuts[i] > first; i-- {
				if msg, ok := v.Items[v.Cuts[i]].(model.InputMessage); ok && msg.Role == model.RoleUser {
					return v.Cuts[i], nil
				}
			}
		}
		return from, nil
	}
}

var errSummaryExchange = errors.New("compaction: single exchange exceeds summary budget")

// splitParallel refines a single span validated by SummaryCuts. Keep leading
// reasoning with the first pair. Never split an opaque provider continuation
// or move a call across a message, tool declaration or other item.
func (v *SummaryView) splitParallel(start, end int) []int {
	for start < end && modelruntime.IsReasoningItem(v.Items[start]) {
		start++
	}
	n := (end - start) / 2
	if n < 2 || start+2*n != end {
		return nil
	}
	calls := make(map[string]model.InputItem, n)
	for _, item := range v.Items[start : start+n] {
		id := modelruntime.FunctionCallID(item)
		if id == "" || calls[id] != nil {
			return nil
		}
		calls[id] = item
	}
	// Retain receipt order, including when tools returned out of order.
	pairs := make([]model.InputItem, 0, 2*n)
	for _, item := range v.Items[start+n : end] {
		out, ok := item.(model.InputFunctionCallOutput)
		if !ok || calls[out.CallID] == nil {
			return nil
		}
		pairs = append(pairs, calls[out.CallID], out)
		delete(calls, out.CallID)
	}
	if v.sourceEnds == nil {
		v.Items = slices.Clone(v.Items)
		v.sourceEnds = make(map[int]int)
	}
	copy(v.Items[start:end], pairs)
	cuts := make([]int, 0, n)
	for i := 1; i <= n; i++ {
		// In the view i pairs occupy 2*i items. In the source the same
		// i results follow all n calls. The final cut remains unchanged.
		cut := start + 2*i
		v.sourceEnds[cut] = start + n + i
		cuts = append(cuts, cut)
	}
	return cuts
}

// SummaryCuts lists safe batch ends and mandatory cuts where
// another output would make a requested call ID ambiguous. Repetitions
// entirely outside the selected results do not force extra requests.
func SummaryCuts(items []model.InputItem, targets []SummaryTarget) (cuts, boundaries []int, err error) {
	open := map[string]bool{}
	last := map[string]int{}
	selected := map[string]bool{}
	start, nativeUntil := 0, 0
	for i, item := range items {
		if native, ok := item.(model.ProviderContext); ok {
			if native.ItemCount < 0 || native.ItemCount > len(items)-i-1 {
				return nil, nil, errors.New("compaction: incomplete provider continuation")
			}
			nativeUntil = i + native.ItemCount
		}
		id, output := modelruntime.ToolBoundary(item)
		switch {
		case output:
			if !open[id] {
				return nil, nil, errors.New("compaction: unmatched tool output")
			}
			delete(open, id)
			target := len(targets) > 0 && targets[0].Index == i
			if target {
				targets = targets[1:]
			}
			if prev, ok := last[id]; ok && prev >= start && (selected[id] || target) {
				if len(cuts) == 0 || cuts[len(cuts)-1] <= prev {
					return nil, nil, errors.New("compaction: ambiguous result in overlapping tool calls")
				}
				start = cuts[len(cuts)-1]
				boundaries = append(boundaries, start)
			}
			last[id], selected[id] = i, target
		case id != "":
			if open[id] {
				return nil, nil, errors.New("compaction: duplicate open tool call")
			}
			open[id] = true
		}
		if i >= nativeUntil && len(open) == 0 && !modelruntime.IsReasoningItem(item) {
			cuts = append(cuts, i+1)
		}
	}
	if len(open) > 0 {
		return nil, nil, errors.New("compaction: incomplete tool exchange")
	}
	return cuts, append(boundaries, len(items)), nil
}
