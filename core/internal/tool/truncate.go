package tool

import (
	"context"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	outputMaxBytes        = publictool.OutputMaxBytes
	commandOutputMaxBytes = publictool.OutputMaxBytes
)

type outputLimit struct {
	maxLines int
	maxBytes int
}

var defaultOutputLimit = outputLimit{maxBytes: outputMaxBytes}
var commandOutputLimit = outputLimit{maxBytes: commandOutputMaxBytes}

type outputTruncation = publictool.OutputTruncation

func truncateOutput(content string, limit outputLimit, keepTail bool) (string, outputTruncation) {
	return publictool.TruncateOutput(content, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func splitOutputLines(content string) []string { return publictool.SplitOutputLines(content) }
func formatOutputSize(bytes int) string        { return publictool.FormatOutputSize(bytes) }

func budgetOutput(ctx context.Context, content string, limit outputLimit, keepTail bool) (string, bool) {
	return publictool.BudgetOutput(ctx, content, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func budgetTextWithError(ctx context.Context, body string, err error, limit outputLimit) (string, bool, int) {
	return publictool.BudgetTextWithError(ctx, body, err, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes})
}

func budgetManagedCommandOutput(ctx context.Context, output publictool.CommandOutput, limit outputLimit, keepTail bool) (publictool.CommandOutput, bool, int) {
	return publictool.BudgetManagedCommandOutput(ctx, output, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func spillToolOutput(ctx context.Context, content, identity string) string {
	return publictool.SpillToolOutput(ctx, content, identity)
}

func toolOutputDirForContext(ctx context.Context) (string, bool) {
	return publictool.ToolOutputDirForContext(ctx)
}

func toolOutputDir() string { return publictool.ToolOutputDir() }

// BudgetModelToolOutput bounds the text content of a single ToolOutput using
// the default model-visible output limit while preserving non-text parts.
func BudgetModelToolOutput(ctx context.Context, output model.ToolOutput) (model.ToolOutput, bool) {
	return publictool.BudgetModelToolOutput(ctx, output)
}

func budgetToolOutputWithStats(ctx context.Context, output model.ToolOutput, limit outputLimit, keepTail bool) (model.ToolOutput, bool, int) {
	return publictool.BudgetToolOutputWithStats(ctx, output, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func budgetModelOutputWithError(ctx context.Context, output model.ToolOutput, err error, limit outputLimit) (model.ToolOutput, bool, int) {
	if err == nil {
		return budgetToolOutputWithStats(ctx, output, limit, false)
	}
	return publictool.BudgetModelOutputWithError(ctx, output, err, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes})
}
