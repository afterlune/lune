package tool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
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

func TestSpillToolOutputUsesUniqueNonOverwritingFilesInSameSession(t *testing.T) {
	baseDir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", baseDir)

	longID := strings.Repeat("run-long-prefix-", 6) + "call_shared_prefix" // > 80 chars, identical across two spills
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID:    "sess-unique-spill",
		InvocationID: longID,
	})

	first := spillToolOutput(ctx, "first-payload", longID)
	second := spillToolOutput(ctx, "second-payload", longID)
	if first == "" || second == "" || first == second {
		t.Fatalf("expected two distinct non-empty spill paths, got %q and %q", first, second)
	}
	if !strings.HasPrefix(filepath.Base(first), "run-long-prefix-run-long-prefix-run-long-") || !strings.HasSuffix(first, ".log") {
		t.Fatalf("spill filename %q did not keep readable prefix", filepath.Base(first))
	}
	got1, err := os.ReadFile(first)
	if err != nil || string(got1) != "first-payload" {
		t.Fatalf("first spill file contents = %q, err=%v", got1, err)
	}
	got2, err := os.ReadFile(second)
	if err != nil || string(got2) != "second-payload" {
		t.Fatalf("second spill file contents = %q, err=%v", got2, err)
	}
}

func TestBudgetTextWithErrorCapsPureAndCombinedErrorsWithinBudget(t *testing.T) {
	baseDir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", baseDir)
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID:    "sess-err-budget",
		InvocationID: "inv-err-budget",
	})

	// 1. Pure oversized error (> 64 KB) is capped and keeps "Error: " prefix.
	hugeErr := errors.New(strings.Repeat("pure-error-line\n", 6000)) // ~96 KB
	pureText, truncated, origBytes := budgetTextWithError(ctx, "", hugeErr, defaultOutputLimit)
	if !truncated || origBytes != len("Error: "+hugeErr.Error()) {
		t.Fatalf("pure error truncated=%v origBytes=%d", truncated, origBytes)
	}
	if !strings.HasPrefix(pureText, "Error: ") || !strings.Contains(pureText, "Warning: truncated output") {
		t.Fatalf("pure error output missing Error prefix or truncation notice")
	}
	if len(pureText) > defaultOutputLimit.maxBytes {
		t.Fatalf("pure error exceeded hard budget: %d > %d bytes", len(pureText), defaultOutputLimit.maxBytes)
	}

	// 2. Oversized output + oversized error fits strictly within 64 KB and keeps Error marker.
	hugeBody := strings.Repeat("body-line\n", 8000) // ~80 KB
	combText, truncated, combOrig := budgetTextWithError(ctx, hugeBody, hugeErr, defaultOutputLimit)
	if !truncated || combOrig != len(hugeBody)+1+len("Error: "+hugeErr.Error()) {
		t.Fatalf("combined truncated=%v combOrig=%d", truncated, combOrig)
	}
	if !strings.Contains(combText, "Warning: truncated output") || !strings.Contains(combText, "\nError: ") || !strings.Contains(combText, "[error truncated]") {
		t.Fatalf("combined output missing expected notice or error marker")
	}
	if len(combText) > defaultOutputLimit.maxBytes {
		t.Fatalf("combined output exceeded hard budget: %d > %d bytes", len(combText), defaultOutputLimit.maxBytes)
	}

	// 3. Small output + oversized error keeps body intact and caps error strictly within 64 KB.
	smallBody := "small prefix\n"
	smallComb, truncated, _ := budgetTextWithError(ctx, smallBody, hugeErr, defaultOutputLimit)
	if !truncated || !strings.HasPrefix(smallComb, smallBody) || !strings.Contains(smallComb, "\nError: ") {
		t.Fatalf("small body + huge error malformed: truncated=%v", truncated)
	}
	if len(smallComb) > defaultOutputLimit.maxBytes {
		t.Fatalf("small+huge error exceeded hard budget: %d > %d bytes", len(smallComb), defaultOutputLimit.maxBytes)
	}
}

func TestHardByteBudgetNeverExceeded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", dir)
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID:    "sess-hard-budget",
		InvocationID: "inv-hard-budget",
	})

	// 1. Single-line clipping never exceeds maxBytes, including tiny budgets and UTF-8.
	for _, tc := range []struct {
		name     string
		content  string
		maxBytes int
	}{
		{"ascii_512", strings.Repeat("z", 2048), 512},
		{"ascii_10", strings.Repeat("z", 100), 10},
		{"utf8_512", strings.Repeat("界", 500), 512},
		{"utf8_7", strings.Repeat("界", 20), 7},
	} {
		t.Run("clip_"+tc.name, func(t *testing.T) {
			out, tr := truncateOutput(tc.content, outputLimit{maxBytes: tc.maxBytes}, false)
			if !tr.Truncated {
				t.Fatalf("expected truncation")
			}
			if len(out) > tc.maxBytes {
				t.Fatalf("len(out)=%d > maxBytes=%d: %q", len(out), tc.maxBytes, out)
			}
		})
	}

	// 2. BudgetOutput respects exact maxBytes including notice and spill path.
	multiLine := strings.Repeat("0123456789abcdef\n", 5000)
	singleLine := strings.Repeat("界", 30000)
	for _, maxBytes := range []int{defaultOutputLimit.maxBytes, 1024, 256, 40} {
		for _, keepTail := range []bool{false, true} {
			for _, content := range []string{multiLine, singleLine} {
				out, truncated := budgetOutput(ctx, content, outputLimit{maxBytes: maxBytes}, keepTail)
				if !truncated {
					t.Fatalf("maxBytes=%d keepTail=%v: expected truncation", maxBytes, keepTail)
				}
				if len(out) > maxBytes {
					t.Fatalf("BudgetOutput maxBytes=%d keepTail=%v: len(out)=%d > %d", maxBytes, keepTail, len(out), maxBytes)
				}
			}
		}
	}

	// 3. BudgetTextWithError respects exact maxBytes across normal and tiny budgets.
	hugeErr := errors.New(strings.Repeat("err-line\n", 1000))
	for _, maxBytes := range []int{1024, 256, 40, 10} {
		out, truncated, _ := budgetTextWithError(ctx, multiLine, hugeErr, outputLimit{maxBytes: maxBytes})
		if !truncated {
			t.Fatalf("BudgetTextWithError maxBytes=%d: expected truncation", maxBytes)
		}
		if len(out) > maxBytes {
			t.Fatalf("BudgetTextWithError maxBytes=%d: len(out)=%d > %d", maxBytes, len(out), maxBytes)
		}
		smallOut, truncated, _ := budgetTextWithError(ctx, "hi\n", hugeErr, outputLimit{maxBytes: maxBytes})
		if !truncated {
			t.Fatalf("BudgetTextWithError small body maxBytes=%d: expected truncation", maxBytes)
		}
		if len(smallOut) > maxBytes {
			t.Fatalf("BudgetTextWithError small body maxBytes=%d: len(out)=%d > %d", maxBytes, len(smallOut), maxBytes)
		}
	}

	// 4. BudgetManagedCommandOutput keeps len(Output)+len(Error) <= maxBytes.
	for _, maxBytes := range []int{defaultOutputLimit.maxBytes, 1024, 256, 40} {
		out, truncated, _ := budgetManagedCommandOutput(ctx, publictool.CommandOutput{
			Output: multiLine,
			Error:  hugeErr.Error(),
		}, outputLimit{maxBytes: maxBytes}, true)
		if !truncated {
			t.Fatalf("BudgetManagedCommandOutput maxBytes=%d: expected truncation", maxBytes)
		}
		if total := len(out.Output) + len(out.Error); total > maxBytes {
			t.Fatalf("BudgetManagedCommandOutput maxBytes=%d: len(Output)=%d + len(Error)=%d = %d > %d", maxBytes, len(out.Output), len(out.Error), total, maxBytes)
		}
	}
}
