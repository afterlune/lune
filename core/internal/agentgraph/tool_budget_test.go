package agentgraph

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
)

func TestBudgetToolOutputBatchTrimsLargestResults(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	agent := &Agent{}
	state := State{}

	large := strings.Repeat("0123456789abcdef0123456789abcdef01234567\n", 1500) // 61 KB
	small := "ok\n"
	for index, text := range []string{large, large, large, large, large, small} {
		state.History.Items = append(state.History.Items, model.InputFunctionCallOutput{
			CallID: "call-" + string(rune('a'+index)),
			Output: model.NewToolOutputText(text),
		})
	}
	agent.budgetToolOutputBatch(context.Background(), &state)

	total := 0
	trimmed := 0
	for _, item := range state.History.Items {
		output, ok := item.(model.InputFunctionCallOutput)
		if !ok || output.Output.Text == nil {
			t.Fatalf("item type changed: %T", item)
		}
		total += len(*output.Output.Text)
		if strings.Contains(*output.Output.Text, "Warning: truncated output") {
			trimmed++
			if !strings.Contains(*output.Output.Text, "Full output: ") {
				t.Fatal("trimmed output does not link the spilled text")
			}
		}
	}
	if len(state.History.Items) != 6 {
		t.Fatalf("items dropped: %d", len(state.History.Items))
	}
	if total > tool.BatchOutputMaxBytes {
		t.Fatalf("batch is %d bytes, budget %d", total, tool.BatchOutputMaxBytes)
	}
	if trimmed == 0 {
		t.Fatal("no tool output was trimmed")
	}
	if last := state.History.Items[len(state.History.Items)-1].(model.InputFunctionCallOutput); *last.Output.Text != small {
		t.Fatalf("small result was modified: %q", *last.Output.Text)
	}
}

func TestBudgetToolOutputBatchLeavesSmallBatchesAlone(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	agent := &Agent{}
	state := State{}
	state.History.Items = append(state.History.Items, model.InputFunctionCallOutput{
		CallID: "call-small",
		Output: model.NewToolOutputText("short output\n"),
	})
	agent.budgetToolOutputBatch(context.Background(), &state)
	output := state.History.Items[0].(model.InputFunctionCallOutput)
	if *output.Output.Text != "short output\n" {
		t.Fatalf("small batch was modified: %q", *output.Output.Text)
	}
}

func TestBudgetToolOutputBatchTrimsOutputPartsAndPreservesImages(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	agent := &Agent{}
	state := State{}

	large := strings.Repeat("0123456789abcdef0123456789abcdef01234567\n", 1500) // 61 KB
	image := model.InputImage{ImageURL: "data:image/png;base64,BBBB", Detail: "auto"}
	for index := 0; index < 5; index++ {
		parts := []model.ContentPart{model.InputText{Text: large}}
		if index == 0 {
			parts = append(parts, image)
		}
		state.History.Items = append(state.History.Items, model.InputFunctionCallOutput{
			CallID: "call-parts-" + string(rune('a'+index)),
			Output: model.NewToolOutputParts(parts...),
		})
	}
	agent.budgetToolOutputBatch(context.Background(), &state)

	total := 0
	trimmed := 0
	for index, item := range state.History.Items {
		output, ok := item.(model.InputFunctionCallOutput)
		if !ok || len(output.Output.Parts) == 0 {
			t.Fatalf("item %d type/parts invalid: %#v", index, item)
		}
		total += tool.ToolOutputTextBytes(output.Output)
		textPart, ok := output.Output.Parts[0].(model.InputText)
		if ok && strings.Contains(textPart.Text, "Warning: truncated output") {
			trimmed++
		}
		if index == 0 {
			if len(output.Output.Parts) != 2 {
				t.Fatalf("first item parts = %d, want 2", len(output.Output.Parts))
			}
			if gotImage, ok := output.Output.Parts[1].(model.InputImage); !ok || gotImage != image {
				t.Fatalf("image part was not preserved: %#v", output.Output.Parts[1])
			}
		}
	}
	if total > tool.BatchOutputMaxBytes {
		t.Fatalf("batch is %d bytes, budget %d", total, tool.BatchOutputMaxBytes)
	}
	if trimmed == 0 {
		t.Fatal("no Output.Parts tool output was trimmed")
	}
}
