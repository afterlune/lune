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

	publictool "github.com/afterlune/lune/core/tool"
)

// Model-visible tool output is bounded by two independent limits; whichever is
// hit first wins. Full output stays available on disk so the model can read the
// parts it still needs instead of replaying everything.
const (
	outputMaxLines = 2000
	outputMaxBytes = 50 * 1024

	// Commands are the usual source of runaway output, and a batch of parallel
	// calls multiplies it, so they get a tighter budget than the generic one.
	commandOutputMaxLines = 2000
	commandOutputMaxBytes = 64 * 1024

	// File reads keep their own 500-line and 20k-rune budgets so paging works.

	// Every tool result added between two model requests shares this budget.
	batchOutputMaxBytes  = 256 * 1024
	batchOutputTrimBytes = 8 * 1024
)

type outputLimit struct {
	maxLines int
	maxBytes int
}

// BatchOutputMaxBytes is the budget shared by every tool result added between
// two model requests.
const (
	BatchOutputMaxBytes  = batchOutputMaxBytes
	BatchOutputTrimBytes = batchOutputTrimBytes
)

var defaultOutputLimit = outputLimit{maxLines: outputMaxLines, maxBytes: outputMaxBytes}

var commandOutputLimit = outputLimit{maxLines: commandOutputMaxLines, maxBytes: commandOutputMaxBytes}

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
	if limit.maxLines <= 0 {
		limit.maxLines = outputMaxLines
	}
	if limit.maxBytes <= 0 {
		limit.maxBytes = outputMaxBytes
	}
	segments := splitOutputLines(content)
	truncation.TotalLines = len(segments)
	if truncation.TotalLines <= limit.maxLines && truncation.TotalBytes <= limit.maxBytes {
		truncation.OutputLines = truncation.TotalLines
		truncation.OutputBytes = truncation.TotalBytes
		return content, truncation
	}

	var kept []string
	bytes := 0
	if keepTail {
		for index := len(segments) - 1; index >= 0; index-- {
			if len(kept) >= limit.maxLines || bytes+len(segments[index]) > limit.maxBytes {
				truncation.TruncatedBy = "bytes"
				break
			}
			kept = append(kept, segments[index])
			bytes += len(segments[index])
		}
		for left, right := 0, len(kept)-1; left < right; left, right = left+1, right-1 {
			kept[left], kept[right] = kept[right], kept[left]
		}
		if len(kept) == limit.maxLines {
			truncation.TruncatedBy = "lines"
		}
	} else {
		for _, segment := range segments {
			if len(kept) >= limit.maxLines || bytes+len(segment) > limit.maxBytes {
				truncation.TruncatedBy = "bytes"
				break
			}
			kept = append(kept, segment)
			bytes += len(segment)
		}
		if len(kept) == limit.maxLines {
			truncation.TruncatedBy = "lines"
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
	return text + "\n\n" + truncation.notice(keepTail, spillToolOutput(content, publictool.InvocationID(ctx))), true
}

// BudgetToolOutput bounds one already-collected tool result by bytes, spilling
// the overflow. Core uses it to keep a batch of parallel tool results inside a
// single budget.
func BudgetToolOutput(content string, maxBytes int) (string, bool) {
	text, truncation := truncateOutput(content, outputLimit{maxLines: outputMaxLines, maxBytes: maxBytes}, true)
	if !truncation.Truncated {
		return content, false
	}
	return text + "\n\n" + truncation.notice(true, spillToolOutput(content, "")), true
}

// spillToolOutput writes the untruncated text to disk and returns its path, or
// an empty string when the write fails.
func spillToolOutput(content, identity string) string {
	dir := strings.TrimSpace(os.Getenv("LUNE_TOOL_OUTPUT_DIR"))
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			base = os.TempDir()
		}
		dir = filepath.Join(base, "lune", "tool-output")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	name := sanitizeOutputName(identity)
	if name == "" {
		digest := sha256.Sum256([]byte(content))
		name = hex.EncodeToString(digest[:8])
	}
	path := filepath.Join(dir, name+".log")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return ""
	}
	return path
}

func sanitizeOutputName(identity string) string {
	var builder strings.Builder
	for _, char := range identity {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9', char == '-', char == '_', char == '.':
			builder.WriteRune(char)
		default:
			builder.WriteRune('-')
		}
		if builder.Len() >= 80 {
			break
		}
	}
	return builder.String()
}
