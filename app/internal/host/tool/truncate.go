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

	"github.com/afterlune/lune/app/internal/host/model"
)

// OutputMaxBytes is the default hard byte budget for model-visible tool output.
const OutputMaxBytes = 64 * 1024

// OutputLimit bounds model-visible tool output by bytes and optionally lines
// (MaxLines <= 0 disables the line limit).
type OutputLimit struct {
	MaxLines int
	MaxBytes int
}

// OutputTruncation describes what a truncation kept.
type OutputTruncation struct {
	Truncated   bool
	TruncatedBy string
	TotalLines  int
	TotalBytes  int
	OutputLines int
	OutputBytes int
}

// TruncateOutput keeps a whole-line window from the head or tail. It never
// returns a partially cut line unless a single line exceeds the byte budget.
func TruncateOutput(content string, limit OutputLimit, keepTail bool) (string, OutputTruncation) {
	truncation := OutputTruncation{TotalBytes: len(content)}
	if limit.MaxBytes <= 0 {
		limit.MaxBytes = OutputMaxBytes
	}
	hasLineLimit := limit.MaxLines > 0
	segments := SplitOutputLines(content)
	truncation.TotalLines = len(segments)
	if (!hasLineLimit || truncation.TotalLines <= limit.MaxLines) && truncation.TotalBytes <= limit.MaxBytes {
		truncation.OutputLines = truncation.TotalLines
		truncation.OutputBytes = truncation.TotalBytes
		return content, truncation
	}

	var kept []string
	bytes := 0
	if keepTail {
		for index := len(segments) - 1; index >= 0; index-- {
			if hasLineLimit && len(kept) >= limit.MaxLines {
				truncation.TruncatedBy = "lines"
				break
			}
			if bytes+len(segments[index]) > limit.MaxBytes {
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
			if hasLineLimit && len(kept) >= limit.MaxLines {
				truncation.TruncatedBy = "lines"
				break
			}
			if bytes+len(segment) > limit.MaxBytes {
				truncation.TruncatedBy = "bytes"
				break
			}
			kept = append(kept, segment)
			bytes += len(segment)
		}
	}

	if len(kept) == 0 && len(segments) > 0 {
		line := segments[0]
		if keepTail {
			line = segments[len(segments)-1]
		}
		kept = []string{clipOutputLine(line, limit.MaxBytes)}
		truncation.TruncatedBy = "bytes"
	}

	text := strings.Join(kept, "")
	truncation.Truncated = true
	truncation.OutputLines = len(kept)
	truncation.OutputBytes = len(text)
	return text, truncation
}

// SplitOutputLines splits content into line segments preserving newlines.
func SplitOutputLines(content string) []string {
	if content == "" {
		return nil
	}
	segments := strings.SplitAfter(content, "\n")
	if segments[len(segments)-1] == "" {
		segments = segments[:len(segments)-1]
	}
	return segments
}

func clipUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	trimmed := s[:maxBytes]
	for len(trimmed) > 0 && !utf8.ValidString(trimmed) {
		trimmed = trimmed[:len(trimmed)-1]
	}
	return trimmed
}

func clipOutputLine(line string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(line) <= maxBytes {
		return line
	}
	marker := "\n[line truncated at " + FormatOutputSize(maxBytes) + "]\n"
	if maxBytes <= len(marker) {
		return clipUTF8(line, maxBytes)
	}
	return clipUTF8(line, maxBytes-len(marker)) + marker
}

// Notice formats the truncation header and optional full-output spill path.
func (t OutputTruncation) Notice(keepTail bool, spillPath string) string {
	header := fmt.Sprintf("Warning: truncated output (original ~%d tokens, %s)", t.TotalBytes/4, FormatOutputSize(t.TotalBytes))
	startLine := 1
	endLine := t.OutputLines
	if keepTail {
		startLine = t.TotalLines - t.OutputLines + 1
		endLine = t.TotalLines
	}
	detail := fmt.Sprintf("[Showing lines %d-%d of %d", startLine, endLine, t.TotalLines)
	if t.TruncatedBy == "bytes" {
		detail += fmt.Sprintf(" (kept %s of %s)", FormatOutputSize(t.OutputBytes), FormatOutputSize(t.TotalBytes))
	}
	if spillPath != "" {
		detail += ". Full output: " + spillPath
	}
	detail += "]"
	return header + "\n" + detail
}

// FormatOutputSize formats a byte count for human-readable truncation notices.
func FormatOutputSize(bytes int) string {
	switch {
	case bytes >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
	case bytes >= 1024:
		return fmt.Sprintf("%.0f KB", float64(bytes)/1024)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// BudgetOutput trims a model-visible copy and spills the full text to disk so
// the model can inspect the rest on demand.
func BudgetOutput(ctx context.Context, content string, limit OutputLimit, keepTail bool) (string, bool) {
	return budgetOutputWithin(ctx, content, limit, keepTail, true)
}

func budgetOutputWithin(ctx context.Context, content string, limit OutputLimit, keepTail, notify bool) (string, bool) {
	if limit.MaxBytes <= 0 {
		limit.MaxBytes = OutputMaxBytes
	}
	segments := SplitOutputLines(content)
	if (limit.MaxLines <= 0 || len(segments) <= limit.MaxLines) && len(content) <= limit.MaxBytes {
		return content, false
	}
	if notify {
		NotifyOutputTruncated(ctx, len(content))
	}
	spillPath := SpillToolOutput(ctx, content, InvocationID(ctx))
	const sep = "\n\n"
	worstNotice := OutputTruncation{
		Truncated:   true,
		TruncatedBy: "bytes",
		TotalLines:  len(segments),
		TotalBytes:  len(content),
		OutputLines: len(segments),
		OutputBytes: len(content),
	}.Notice(keepTail, spillPath)
	bodyBudget := limit.MaxBytes - len(sep) - len(worstNotice)
	for range 6 {
		if bodyBudget <= 0 {
			return clipUTF8(worstNotice, limit.MaxBytes), true
		}
		text, truncation := TruncateOutput(content, OutputLimit{MaxLines: limit.MaxLines, MaxBytes: bodyBudget}, keepTail)
		notice := truncation.Notice(keepTail, spillPath)
		combined := text + sep + notice
		if len(combined) <= limit.MaxBytes {
			return combined, true
		}
		bodyBudget -= len(combined) - limit.MaxBytes
	}
	return clipUTF8(worstNotice, limit.MaxBytes), true
}

// SpillToolOutput writes untruncated output to a unique file under ToolOutputDir.
func SpillToolOutput(ctx context.Context, content, identity string) string {
	dir, _ := ToolOutputDirForContext(ctx)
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

// ToolOutputDirForContext returns the session-scoped tool output spill directory.
func ToolOutputDirForContext(ctx context.Context) (string, bool) {
	base := ToolOutputDir()
	if base == "" {
		return "", false
	}
	sessionID := strings.TrimSpace(CallIdentityFromContext(ctx).SessionID)
	if sessionID != "" {
		return filepath.Join(base, sessionOutputSubdir(sessionID)), true
	}
	return base, false
}

// ToolOutputDir returns the base directory for spilled tool outputs.
func ToolOutputDir() string {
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

// BudgetTextWithError budgets combined body + error text while reserving space
// for the error line.
func BudgetTextWithError(ctx context.Context, body string, err error, limit OutputLimit) (string, bool, int) {
	if limit.MaxBytes <= 0 {
		limit.MaxBytes = OutputMaxBytes
	}
	if err == nil {
		budgeted, truncated := BudgetOutput(ctx, body, limit, false)
		if !truncated {
			return body, false, 0
		}
		return budgeted, true, len(body)
	}
	if strings.TrimSpace(body) == "" {
		full := "Error: " + err.Error()
		budgeted, truncated := BudgetOutput(ctx, full, limit, false)
		if !truncated {
			return full, false, 0
		}
		return budgeted, true, len(full)
	}
	errLine := "Error: " + err.Error()
	full := body + "\n" + errLine
	fullLines := SplitOutputLines(full)
	if len(full) <= limit.MaxBytes && (limit.MaxLines <= 0 || len(fullLines) <= limit.MaxLines) {
		return full, false, 0
	}

	spillPath := SpillToolOutput(ctx, full, InvocationID(ctx))
	NotifyOutputTruncated(ctx, len(full))

	worstNotice := OutputTruncation{
		Truncated:   true,
		TruncatedBy: "bytes",
		TotalLines:  len(fullLines),
		TotalBytes:  len(full),
		OutputLines: len(fullLines),
		OutputBytes: len(full),
	}.Notice(false, spillPath)

	const bodyNoticeSep = "\n\n"
	const noticeErrSep = "\n"

	// First try fitting body + notice + error strictly within limit.MaxBytes.
	overhead := len(bodyNoticeSep) + len(worstNotice) + len(noticeErrSep)
	available := limit.MaxBytes - overhead
	if available > 0 {
		errReserve := min(len(errLine), max(min(4*1024, available), available-len(body)))
		if errReserve > available {
			errReserve = available
		}
		bodyBudget := available - errReserve
		for range 6 {
			if bodyBudget <= 0 {
				break
			}
			keptBody, bodyTrunc := TruncateOutput(body, OutputLimit{MaxLines: limit.MaxLines, MaxBytes: bodyBudget}, false)
			errBudget := available - len(keptBody)
			if errBudget < 0 {
				bodyBudget += errBudget
				continue
			}
			keptErr := clipErrorLine(errLine, errBudget)
			truncation := OutputTruncation{
				Truncated:   true,
				TruncatedBy: "bytes",
				TotalLines:  len(fullLines),
				TotalBytes:  len(full),
				OutputLines: bodyTrunc.OutputLines + len(SplitOutputLines(keptErr)),
				OutputBytes: len(keptBody) + len(keptErr),
			}
			if keptBody != "" {
				truncation.OutputBytes++
			}
			notice := truncation.Notice(false, spillPath)
			var combined string
			if keptBody == "" {
				combined = notice + noticeErrSep + keptErr
			} else {
				combined = keptBody + bodyNoticeSep + notice + noticeErrSep + keptErr
			}
			if len(combined) <= limit.MaxBytes {
				return combined, true, len(full)
			}
			bodyBudget -= len(combined) - limit.MaxBytes
		}
	}

	// Next try fitting notice + error strictly within limit.MaxBytes.
	errOnlyBudget := limit.MaxBytes - len(worstNotice) - len(noticeErrSep)
	if errOnlyBudget >= 0 {
		keptErr := clipErrorLine(errLine, errOnlyBudget)
		truncation := OutputTruncation{
			Truncated:   true,
			TruncatedBy: "bytes",
			TotalLines:  len(fullLines),
			TotalBytes:  len(full),
			OutputLines: len(SplitOutputLines(keptErr)),
			OutputBytes: len(keptErr),
		}
		notice := truncation.Notice(false, spillPath)
		combined := notice + noticeErrSep + keptErr
		if len(combined) <= limit.MaxBytes {
			return combined, true, len(full)
		}
	}

	// Tiny budget fallback: hard-cap the error line to limit.MaxBytes.
	return clipErrorLine(errLine, limit.MaxBytes), true, len(full)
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
		return clipUTF8(errLine, maxBytes)
	}
	return clipUTF8(errLine, maxBytes-len(marker)) + marker
}

// BudgetModelOutputWithError budgets text content of output plus err while
// preserving non-text parts.
func BudgetModelOutputWithError(ctx context.Context, output model.ToolOutput, err error, limit OutputLimit) (model.ToolOutput, bool, int) {
	if err == nil {
		return BudgetToolOutputWithStats(ctx, output, limit, false)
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
	budgetedText, truncated, origBytes := BudgetTextWithError(ctx, combinedText, err, limit)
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

// BudgetManagedCommandOutput bounds command output and error text under limit.
func BudgetManagedCommandOutput(ctx context.Context, output CommandOutput, limit OutputLimit, keepTail bool) (CommandOutput, bool, int) {
	if limit.MaxBytes <= 0 {
		limit.MaxBytes = OutputMaxBytes
	}
	if output.Error == "" {
		budgeted, truncated := BudgetOutput(ctx, output.Output, limit, keepTail)
		if !truncated {
			return output, false, 0
		}
		origBytes := len(output.Output)
		output.Output = budgeted
		return output, true, origBytes
	}
	rawOut := output.Output
	rawErr := output.Error
	outLines := SplitOutputLines(rawOut)
	if len(rawOut)+len(rawErr) <= limit.MaxBytes && (limit.MaxLines <= 0 || len(outLines) <= limit.MaxLines) {
		return output, false, 0
	}

	origBytes := len(rawOut) + len(rawErr)
	errReserve := min(len(rawErr), max(4*1024, limit.MaxBytes-len(rawOut)))
	errFloor := min(len(rawErr), min(256, limit.MaxBytes))
	if errReserve < errFloor {
		errReserve = errFloor
	}
	if errReserve > limit.MaxBytes {
		errReserve = limit.MaxBytes
	}
	outBudget := limit.MaxBytes - errReserve
	if outBudget > 0 && rawOut != "" {
		output.Output, _ = budgetOutputWithin(ctx, rawOut, OutputLimit{MaxLines: limit.MaxLines, MaxBytes: outBudget}, keepTail, false)
	} else {
		output.Output = ""
	}

	errBudget := limit.MaxBytes - len(output.Output)
	if errBudget <= 0 {
		output.Error = ""
	} else if len(rawErr) > errBudget {
		output.Error, _ = budgetOutputWithin(ctx, rawErr, OutputLimit{MaxBytes: errBudget}, false, false)
	}
	NotifyOutputTruncated(ctx, origBytes)
	return output, true, origBytes
}

// BudgetModelToolOutput bounds the text content of a single ToolOutput using
// OutputMaxBytes while preserving non-text parts.
func BudgetModelToolOutput(ctx context.Context, output model.ToolOutput) (model.ToolOutput, bool) {
	budgeted, truncated, _ := BudgetToolOutputWithStats(ctx, output, OutputLimit{MaxBytes: OutputMaxBytes}, false)
	return budgeted, truncated
}

// BudgetToolOutputWithStats bounds text content and returns whether truncation
// occurred along with the original byte length.
func BudgetToolOutputWithStats(ctx context.Context, output model.ToolOutput, limit OutputLimit, keepTail bool) (model.ToolOutput, bool, int) {
	if output.Text != nil {
		origLen := len(*output.Text)
		trimmed, truncated := BudgetOutput(ctx, *output.Text, limit, keepTail)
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
	trimmed, truncated := BudgetOutput(ctx, combined, limit, keepTail)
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
