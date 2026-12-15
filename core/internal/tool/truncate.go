package tool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

// Model-visible tool output is bounded by bytes (and optionally by lines when
// maxLines > 0; maxLines <= 0 disables the line limit). Full output stays
// available on disk so the model can read the parts it still needs instead of
// replaying everything.
const (
	outputMaxBytes = 64 * 1024

	// Commands share the 64 KB default byte budget; max lines is unlimited unless
	// configured via runtime.commandOutputMaxLines.
	commandOutputMaxBytes = outputMaxBytes

	// File reads keep their own 500-line and 20k-rune budgets so paging works.
)

type outputLimit struct {
	maxLines int
	maxBytes int
}

var defaultOutputLimit = outputLimit{maxBytes: outputMaxBytes}

var commandOutputLimit = outputLimit{maxBytes: commandOutputMaxBytes}

// outputTruncation describes what a truncation kept.
type outputTruncation struct {
	Truncated   bool
	TruncatedBy string
	TotalLines  int
	TotalBytes  int
	OutputLines int
	OutputBytes int
}

// truncateOutput keeps a whole-line window from the head or the tail. It never
// returns a partially cut line unless a single line exceeds the byte budget by
// itself.
func truncateOutput(content string, limit outputLimit, keepTail bool) (string, outputTruncation) {
	truncation := outputTruncation{TotalBytes: len(content)}
	if limit.maxBytes <= 0 {
		limit.maxBytes = outputMaxBytes
	}
	hasLineLimit := limit.maxLines > 0
	segments := splitOutputLines(content)
	truncation.TotalLines = len(segments)
	if (!hasLineLimit || truncation.TotalLines <= limit.maxLines) && truncation.TotalBytes <= limit.maxBytes {
		truncation.OutputLines = truncation.TotalLines
		truncation.OutputBytes = truncation.TotalBytes
		return content, truncation
	}

	var kept []string
	bytes := 0
	if keepTail {
		for index := len(segments) - 1; index >= 0; index-- {
			if hasLineLimit && len(kept) >= limit.maxLines {
				truncation.TruncatedBy = "lines"
				break
			}
			if bytes+len(segments[index]) > limit.maxBytes {
				truncation.TruncatedBy = "bytes"
				break
			}
			kept = append(kept, segments[index])
			bytes += len(segments[index])
		}
		for left, right := 0, len(kept)-1; left < right; left, right = left+1, right-1 {
			kept[left], kept[right] = kept[right], kept[left]
		}
	} else {
		for _, segment := range segments {
			if hasLineLimit && len(kept) >= limit.maxLines {
				truncation.TruncatedBy = "lines"
				break
			}
			if bytes+len(segment) > limit.maxBytes {
				truncation.TruncatedBy = "bytes"
				break
			}
			kept = append(kept, segment)
			bytes += len(segment)
		}
	}

	if len(kept) == 0 && len(segments) > 0 {
		// A single line larger than the byte budget: keep what fits.
		line := segments[0]
		if keepTail {
			line = segments[len(segments)-1]
		}
		kept = []string{clipOutputLine(line, limit.maxBytes)}
		truncation.TruncatedBy = "bytes"
	}

	text := strings.Join(kept, "")
	truncation.Truncated = true
	truncation.OutputLines = len(kept)
	truncation.OutputBytes = len(text)
	return text, truncation
}

func splitOutputLines(content string) []string {
	if content == "" {
		return nil
	}
	segments := strings.SplitAfter(content, "\n")
	if segments[len(segments)-1] == "" {
		segments = segments[:len(segments)-1]
	}
	return segments
}

func clipOutputLine(line string, maxBytes int) string {
	if len(line) <= maxBytes {
		return line
	}
	trimmed := line[:maxBytes]
	for len(trimmed) > 0 && !utf8.ValidString(trimmed) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return trimmed + "\n[line truncated at " + formatOutputSize(maxBytes) + "]\n"
}

// notice explains the truncation and where the full text lives.
func (t outputTruncation) notice(keepTail bool, spillPath string) string {
	header := fmt.Sprintf("Warning: truncated output (original ~%d tokens, %s)", t.TotalBytes/4, formatOutputSize(t.TotalBytes))
	startLine := 1
	endLine := t.OutputLines
	if keepTail {
		startLine = t.TotalLines - t.OutputLines + 1
		endLine = t.TotalLines
	}
	detail := fmt.Sprintf("[Showing lines %d-%d of %d", startLine, endLine, t.TotalLines)
	if t.TruncatedBy == "bytes" {
		detail += fmt.Sprintf(" (kept %s of %s)", formatOutputSize(t.OutputBytes), formatOutputSize(t.TotalBytes))
	}
	if spillPath != "" {
		detail += ". Full output: " + spillPath
	}
	detail += "]"
	return header + "\n" + detail
}

func formatOutputSize(bytes int) string {
	switch {
	case bytes >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
	case bytes >= 1024:
		return fmt.Sprintf("%.0f KB", float64(bytes)/1024)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// budgetOutput trims a model-visible copy and spills the full text to the user
// cache directory so the model can read the rest on demand. It reports whether
// anything was dropped.
func budgetOutput(ctx context.Context, content string, limit outputLimit, keepTail bool) (string, bool) {
	text, truncation := truncateOutput(content, limit, keepTail)
	if !truncation.Truncated {
		return content, false
	}
	publictool.NotifyOutputTruncated(ctx, len(content))
	return text + "\n\n" + truncation.notice(keepTail, spillToolOutput(ctx, content, publictool.InvocationID(ctx))), true
}

func budgetTextWithError(ctx context.Context, body string, err error, limit outputLimit) (string, bool, int) {
	if limit.maxBytes <= 0 {
		limit.maxBytes = defaultOutputLimit.maxBytes
	}
	if err == nil {
		budgeted, truncated := budgetOutput(ctx, body, limit, false)
		if !truncated {
			return body, false, 0
		}
		return budgeted, true, len(body)
	}
	if strings.TrimSpace(body) == "" {
		full := "Error: " + err.Error()
		budgeted, truncated := budgetOutput(ctx, full, limit, false)
		if !truncated {
			return full, false, 0
		}
		return budgeted, true, len(full)
	}
	errLine := "Error: " + err.Error()
	full := body + "\n" + errLine
	fullLines := splitOutputLines(full)
	if len(full) <= limit.maxBytes && (limit.maxLines <= 0 || len(fullLines) <= limit.maxLines) {
		return full, false, 0
	}

	spillPath := spillToolOutput(ctx, full, publictool.InvocationID(ctx))
	publictool.NotifyOutputTruncated(ctx, len(full))

	errReserve := min(len(errLine)+1, max(4*1024, limit.maxBytes-len(body)))
	if errReserve > limit.maxBytes {
		errReserve = limit.maxBytes
	}
	bodyBudget := limit.maxBytes - errReserve
	var (
		keptBody  string
		bodyTrunc outputTruncation
	)
	if bodyBudget > 0 {
		keptBody, bodyTrunc = truncateOutput(body, outputLimit{maxLines: limit.maxLines, maxBytes: bodyBudget}, false)
	}
	errBudget := limit.maxBytes - len(keptBody)
	if keptBody != "" {
		errBudget--
	}
	if errBudget < min(len(errLine), 256) {
		errBudget = min(len(errLine), 256)
	}
	keptErr := clipErrorLine(errLine, errBudget)
	truncation := outputTruncation{
		Truncated:   true,
		TruncatedBy: "bytes",
		TotalLines:  len(fullLines),
		TotalBytes:  len(full),
		OutputLines: bodyTrunc.OutputLines + len(splitOutputLines(keptErr)),
		OutputBytes: len(keptBody) + len(keptErr),
	}
	if keptBody != "" {
		truncation.OutputBytes++
	}
	notice := truncation.notice(false, spillPath)
	if keptBody == "" {
		return notice + "\n" + keptErr, true, len(full)
	}
	return keptBody + "\n\n" + notice + "\n" + keptErr, true, len(full)
}

func budgetManagedCommandOutput(ctx context.Context, output publictool.CommandOutput, limit outputLimit, keepTail bool) (publictool.CommandOutput, bool, int) {
	if limit.maxBytes <= 0 {
		limit.maxBytes = commandOutputMaxBytes
	}
	if output.Error == "" {
		budgeted, truncated := budgetOutput(ctx, output.Output, limit, keepTail)
		if !truncated {
			return output, false, 0
		}
		origBytes := len(output.Output)
		output.Output = budgeted
		return output, true, origBytes
	}
	rawOut := output.Output
	rawErr := output.Error
	outLines := splitOutputLines(rawOut)
	if len(rawOut)+len(rawErr) <= limit.maxBytes && (limit.maxLines <= 0 || len(outLines) <= limit.maxLines) {
		return output, false, 0
	}

	origBytes := len(rawOut) + len(rawErr)
	errReserve := min(len(rawErr), max(4*1024, limit.maxBytes-len(rawOut)))
	if errReserve > limit.maxBytes {
		errReserve = limit.maxBytes
	}
	outBudget := limit.maxBytes - errReserve
	keptOutBytes := 0
	if outBudget > 0 {
		outText, outTrunc := truncateOutput(rawOut, outputLimit{maxLines: limit.maxLines, maxBytes: outBudget}, keepTail)
		keptOutBytes = len(outText)
		if outTrunc.Truncated {
			output.Output = outText + "\n\n" + outTrunc.notice(keepTail, spillToolOutput(ctx, rawOut, publictool.InvocationID(ctx)))
		}
	} else if rawOut != "" {
		outTrunc := outputTruncation{
			Truncated:   true,
			TruncatedBy: "bytes",
			TotalLines:  len(outLines),
			TotalBytes:  len(rawOut),
		}
		output.Output = outTrunc.notice(keepTail, spillToolOutput(ctx, rawOut, publictool.InvocationID(ctx)))
	}

	errBudget := limit.maxBytes - keptOutBytes
	if floor := min(len(rawErr), 256); errBudget < floor {
		errBudget = floor
	}
	if len(rawErr) > errBudget {
		errText, errTrunc := truncateOutput(rawErr, outputLimit{maxBytes: errBudget}, false)
		output.Error = errText + "\n\n" + errTrunc.notice(false, spillToolOutput(ctx, rawErr, publictool.InvocationID(ctx)))
	}
	publictool.NotifyOutputTruncated(ctx, origBytes)
	return output, true, origBytes
}

func clipErrorLine(errLine string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(errLine) <= maxBytes {
		return errLine
	}
	const marker = " [error truncated]"
	if maxBytes <= len(marker) {
		trimmed := errLine[:maxBytes]
		for len(trimmed) > 0 && !utf8.ValidString(trimmed) {
			trimmed = trimmed[:len(trimmed)-1]
		}
		return trimmed
	}
	keep := errLine[:maxBytes-len(marker)]
	for len(keep) > 0 && !utf8.ValidString(keep) {
		keep = keep[:len(keep)-1]
	}
	return keep + marker
}

// BudgetModelToolOutput bounds the text content of a single ToolOutput using
// the default model-visible output limit while preserving non-text parts.
func BudgetModelToolOutput(ctx context.Context, output model.ToolOutput) (model.ToolOutput, bool) {
	budgeted, truncated, _ := budgetToolOutputWithStats(ctx, output, defaultOutputLimit, false)
	return budgeted, truncated
}

func budgetModelOutputWithError(ctx context.Context, output model.ToolOutput, err error, limit outputLimit) (model.ToolOutput, bool, int) {
	if err == nil {
		return budgetToolOutputWithStats(ctx, output, limit, false)
	}
	var (
		combinedText string
		nonTextParts []model.ContentPart
	)
	if output.Text != nil {
		combinedText = *output.Text
	} else if len(output.Parts) > 0 {
		texts := make([]string, 0, len(output.Parts))
		for _, part := range output.Parts {
			if text, ok := contentPartText(part); ok {
				texts = append(texts, text)
			} else {
				nonTextParts = append(nonTextParts, part)
			}
		}
		combinedText = strings.Join(texts, "\n")
	}
	budgetedText, truncated, origBytes := budgetTextWithError(ctx, combinedText, err, limit)
	if !truncated {
		errPart := model.InputText{Text: "Error: " + err.Error()}
		if output.Text != nil {
			return model.NewToolOutputParts(model.InputText{Text: *output.Text}, errPart), false, 0
		}
		parts := append([]model.ContentPart(nil), output.Parts...)
		parts = append(parts, errPart)
		return model.NewToolOutputParts(parts...), false, 0
	}
	if len(nonTextParts) == 0 {
		return model.NewToolOutputText(budgetedText), true, origBytes
	}
	parts := make([]model.ContentPart, 0, 1+len(nonTextParts))
	parts = append(parts, model.InputText{Text: budgetedText})
	parts = append(parts, nonTextParts...)
	return model.NewToolOutputParts(parts...), true, origBytes
}

func budgetToolOutputWithStats(ctx context.Context, output model.ToolOutput, limit outputLimit, keepTail bool) (model.ToolOutput, bool, int) {
	if output.Text != nil {
		origLen := len(*output.Text)
		trimmed, truncated := budgetOutput(ctx, *output.Text, limit, keepTail)
		if !truncated {
			return output, false, 0
		}
		return model.NewToolOutputText(trimmed), true, origLen
	}
	if len(output.Parts) == 0 {
		return output, false, 0
	}
	texts := make([]string, 0, len(output.Parts))
	for _, part := range output.Parts {
		if text, ok := contentPartText(part); ok {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return output, false, 0
	}
	combined := strings.Join(texts, "\n")
	trimmed, truncated := budgetOutput(ctx, combined, limit, keepTail)
	if !truncated {
		return output, false, 0
	}
	parts := make([]model.ContentPart, 0, len(output.Parts))
	inserted := false
	for _, part := range output.Parts {
		if _, ok := contentPartText(part); ok {
			if !inserted {
				parts = append(parts, model.InputText{Text: trimmed})
				inserted = true
			}
			continue
		}
		parts = append(parts, part)
	}
	return model.NewToolOutputParts(parts...), true, len(combined)
}

func contentPartText(part model.ContentPart) (string, bool) {
	switch value := part.(type) {
	case model.InputText:
		return value.Text, true
	case model.OutputText:
		return value.Text, true
	case model.ReasoningText:
		return value.Text, true
	default:
		return "", false
	}
}

// spillToolOutput writes the untruncated text to a unique file on disk and
// returns its path, or an empty string when the write fails.
func spillToolOutput(ctx context.Context, content, identity string) string {
	dir, _ := toolOutputDirForContext(ctx)
	if dir == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	prefix := sanitizeOutputPrefix(identity)
	file, err := os.CreateTemp(dir, prefix+"-*.log")
	if err != nil {
		return ""
	}
	path := file.Name()
	if _, err := file.WriteString(content); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return ""
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return ""
	}
	return path
}

func toolOutputDirForContext(ctx context.Context) (string, bool) {
	base := toolOutputDir()
	if base == "" {
		return "", false
	}
	sessionID := strings.TrimSpace(publictool.CallIdentityFromContext(ctx).SessionID)
	if sessionID != "" {
		return filepath.Join(base, sessionOutputSubdir(sessionID)), true
	}
	return base, false
}

func sessionOutputSubdir(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	shortHash := hex.EncodeToString(sum[:8])
	var prefix strings.Builder
	for _, char := range sessionID {
		switch {
		case (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_':
			prefix.WriteRune(char)
		}
		if prefix.Len() >= 32 {
			break
		}
	}
	if prefix.Len() == 0 {
		return "session-" + shortHash
	}
	return "session-" + prefix.String() + "-" + shortHash
}

func toolOutputDir() string {
	dir := strings.TrimSpace(os.Getenv("LUNE_TOOL_OUTPUT_DIR"))
	if dir != "" {
		return dir
	}
	base, err := os.UserCacheDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "lune", "tool-output")
}

func sanitizeOutputPrefix(identity string) string {
	var builder strings.Builder
	for _, char := range identity {
		switch {
		case (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_':
			builder.WriteRune(char)
		}
		if builder.Len() >= 40 {
			break
		}
	}
	if builder.Len() == 0 {
		return "output"
	}
	return builder.String()
}
