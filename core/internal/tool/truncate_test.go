package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
)

func TestTruncateOutputKeepsShortContentUnchanged(t *testing.T) {
	content := "line one\nline two\n"
	text, truncation := truncateOutput(content, defaultOutputLimit, true)
	if text != content || truncation.Truncated {
		t.Fatalf("short output was modified: %q %+v", text, truncation)
	}
}

func TestTruncateOutputKeepsTheTailByLines(t *testing.T) {
	var builder strings.Builder
	for index := 1; index <= 5000; index++ {
		builder.WriteString("output line ")
		builder.WriteString(strings.Repeat("x", 10))
		builder.WriteString("\n")
	}
	content := builder.String()
	limit := outputLimit{maxLines: 100, maxBytes: 1 << 20}
	text, truncation := truncateOutput(content, limit, true)
	if !truncation.Truncated || truncation.TruncatedBy != "lines" {
		t.Fatalf("truncation = %+v", truncation)
	}
	if got := strings.Count(text, "\n"); got != 100 {
		t.Fatalf("kept %d lines, want 100", got)
	}
	if !strings.HasSuffix(content, text) {
		t.Fatal("tail window does not end at the original last line")
	}
	if truncation.TotalLines != 5000 {
		t.Fatalf("total lines = %d", truncation.TotalLines)
	}
}

func TestTruncateOutputKeepsTheTailByBytesWithoutCuttingLines(t *testing.T) {
	var builder strings.Builder
	for index := 0; index < 200; index++ {
		builder.WriteString(strings.Repeat("y", 500))
		builder.WriteString("\n")
	}
	content := builder.String()
	limit := outputLimit{maxLines: 10_000, maxBytes: 4096}
	text, truncation := truncateOutput(content, limit, true)
	if !truncation.Truncated || truncation.TruncatedBy != "bytes" {
		t.Fatalf("truncation = %+v", truncation)
	}
	if len(text) > limit.maxBytes {
		t.Fatalf("kept %d bytes, budget %d", len(text), limit.maxBytes)
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if len(line) != 500 {
			t.Fatalf("line was cut: %d bytes", len(line))
		}
	}
}

func TestBudgetOutputSpillsFullTextAndLinksIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", dir)
	content := strings.Repeat("0123456789abcdef\n", 5000)
	output, truncated := budgetOutput(context.Background(), content, defaultOutputLimit, true)
	if !truncated {
		t.Fatal("large output was not truncated")
	}
	if len(output) >= len(content) {
		t.Fatalf("model output was not trimmed: %d vs %d", len(output), len(content))
	}
	if !strings.Contains(output, "Warning: truncated output") || !strings.Contains(output, "Full output: ") {
		t.Fatalf("missing truncation notice: %q", output[len(output)-300:])
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("spill files = %v, err = %v", files, err)
	}
	spilled, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	if string(spilled) != content {
		t.Fatalf("spilled %d bytes, want %d", len(spilled), len(content))
	}
	if !strings.Contains(output, filepath.Join(dir, files[0].Name())) {
		t.Fatal("notice does not link the spilled file")
	}
}

func TestBudgetOutputLeavesSmallContentAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", dir)
	content := "ok\n"
	output, truncated := budgetOutput(context.Background(), content, defaultOutputLimit, true)
	if truncated || output != content {
		t.Fatalf("small output changed: %q truncated=%v", output, truncated)
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) != 0 {
		t.Fatalf("spill directory should stay empty, got %d entries", len(entries))
	}
}

func TestBudgetToolOutputPartsTruncatesTextAndPreservesBinaryParts(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", dir)

	large := strings.Repeat("mcp-line-payload\n", 5000)
	image := model.InputImage{ImageURL: "data:image/png;base64,AAAA", Detail: "auto"}
	output := model.NewToolOutputParts(
		model.InputText{Text: "prefix\n"},
		image,
		model.OutputText{Text: large},
	)
	trimmed, truncated := BudgetModelToolOutput(context.Background(), output)
	if !truncated {
		t.Fatal("expected large Output.Parts text to be truncated")
	}
	if len(trimmed.Parts) != 2 {
		t.Fatalf("parts count = %d, want 2 (1 budgeted text + 1 preserved image)", len(trimmed.Parts))
	}
	textPart, ok := trimmed.Parts[0].(model.InputText)
	if !ok {
		t.Fatalf("first part type = %T, want InputText", trimmed.Parts[0])
	}
	if !strings.Contains(textPart.Text, "Warning: truncated output") || !strings.Contains(textPart.Text, "Full output: ") {
		t.Fatalf("missing truncation notice in budgeted text: %q", textPart.Text)
	}
	if gotImage, ok := trimmed.Parts[1].(model.InputImage); !ok || gotImage != image {
		t.Fatalf("second part = %#v, want preserved image %#v", trimmed.Parts[1], image)
	}
}

func TestTruncateOutputDefaultAllowsUnlimitedLinesWithinByteBudget(t *testing.T) {
	content := strings.Repeat("x\n", 3000) // 6000 bytes, well over 2000 lines but under 50 KB / 64 KB
	for _, tc := range []struct {
		name  string
		limit outputLimit
	}{
		{name: "defaultOutputLimit", limit: defaultOutputLimit},
		{name: "commandOutputLimit", limit: commandOutputLimit},
		{name: "explicitZeroLines", limit: outputLimit{maxLines: 0, maxBytes: 8192}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, truncation := truncateOutput(content, tc.limit, true)
			if truncation.Truncated || text != content {
				t.Fatalf("expected unlimited lines within byte budget to remain untruncated, got %+v", truncation)
			}
		})
	}
}

func TestTruncateOutputZeroMaxLinesTruncatesStrictlyByBytes(t *testing.T) {
	// Multi-line overflow beyond maxBytes.
	multiLine := strings.Repeat("0123456789abcdef\n", 300) // 5100 bytes
	text, truncation := truncateOutput(multiLine, outputLimit{maxLines: 0, maxBytes: 1024}, true)
	if !truncation.Truncated || truncation.TruncatedBy != "bytes" {
		t.Fatalf("multi-line truncation = %+v, want TruncatedBy=bytes", truncation)
	}
	if len(text) > 1024 {
		t.Fatalf("kept %d bytes, want <= 1024", len(text))
	}

	// Single-line overflow beyond maxBytes.
	singleLine := strings.Repeat("z", 2048)
	singleText, singleTrunc := truncateOutput(singleLine, outputLimit{maxLines: 0, maxBytes: 512}, true)
	if !singleTrunc.Truncated || singleTrunc.TruncatedBy != "bytes" {
		t.Fatalf("single-line truncation = %+v, want TruncatedBy=bytes", singleTrunc)
	}
	if !strings.Contains(singleText, "[line truncated at 512 B]") {
		t.Fatalf("single-line truncation missing marker: %q", singleText)
	}
}
