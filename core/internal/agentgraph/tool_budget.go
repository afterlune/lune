package agentgraph

import (
	"context"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
)

// budgetToolOutputBatch caps the total size of the tool results collected since
// the previous model request. A round of parallel calls can add several large
// outputs at once, so the per-tool budget alone does not bound the request.
//
// The largest result is trimmed first and every trim keeps the tail plus a spill
// path. The transcript keeps the untrimmed text.
func (a *Agent) budgetToolOutputBatch(ctx context.Context, state *State) {
	if state == nil || len(state.History.Items) == 0 {
		return
	}
	start := state.LastRequest.Items
	if start < 0 || start > len(state.History.Items) {
		start = 0
	}
	var indices []int
	for index := start; index < len(state.History.Items); index++ {
		if _, ok := state.History.Items[index].(model.InputFunctionCallOutput); ok {
			indices = append(indices, index)
		}
	}
	if len(indices) == 0 || batchOutputTotal(state, indices) <= tool.BatchOutputMaxBytes {
		return
	}

	const floorBytes = 2048
	for batchOutputTotal(state, indices) > tool.BatchOutputMaxBytes {
		largest := -1
		largestSize := 0
		for _, index := range indices {
			if size := outputTextSize(state, index); size > largestSize {
				largest, largestSize = index, size
			}
		}
		if largest < 0 || largestSize <= floorBytes {
			return
		}
		total := batchOutputTotal(state, indices)
		target := largestSize - (total - tool.BatchOutputMaxBytes) - 256
		if target < floorBytes {
			target = floorBytes
		}
		output := state.History.Items[largest].(model.InputFunctionCallOutput)
		trimmed, truncated := tool.BudgetToolOutput(*output.Output.Text, target)
		if !truncated || len(trimmed) >= largestSize {
			return
		}
		output.Output = model.NewToolOutputText(trimmed)
		state.History.Items[largest] = output
		if a.options.CacheWire != nil {
			a.options.CacheWire.RecordToolTruncation()
		}
		if logger := a.options.Logger; logger != nil {
			logger.InfoContext(ctx, "tool output truncated",
				"tool_call_id", output.CallID,
				"original_bytes", largestSize,
				"kept_bytes", len(trimmed),
				"batch_bytes", total-largestSize+len(trimmed),
			)
		}
	}
}

func batchOutputTotal(state *State, indices []int) int {
	total := 0
	for _, index := range indices {
		total += outputTextSize(state, index)
	}
	return total
}

func outputTextSize(state *State, index int) int {
	output, ok := state.History.Items[index].(model.InputFunctionCallOutput)
	if !ok || output.Output.Text == nil {
		return 0
	}
	return len(*output.Output.Text)
}
