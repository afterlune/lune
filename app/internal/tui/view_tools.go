package tui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/afterlune/lune/app/internal/terminaltext"
	"github.com/charmbracelet/x/ansi"
)

const (
	toolPreviewLineLimit = 3
)

// splitTruncationNotice separates Core's trailing "Warning: truncated output"
// block from the tool output body so collapsed tail previews show actual errors
// instead of the notice lines.
func splitTruncationNotice(output string) (string, bool) {
	trimmed := strings.TrimRight(output, "\r\n")
	if trimmed == "" {
		return "", false
	}
	lines := strings.Split(trimmed, "\n")
	n := len(lines)
	if n >= 2 &&
		strings.HasPrefix(lines[n-2], "Warning: truncated output (") &&
		strings.HasPrefix(lines[n-1], "[Showing lines ") &&
		strings.HasSuffix(lines[n-1], "]") {
		body := strings.TrimRight(strings.Join(lines[:n-2], "\n"), "\r\n")
		return body, true
	}
	if strings.HasPrefix(lines[n-1], "Warning: truncated output (") {
		body := strings.TrimRight(strings.Join(lines[:n-1], "\n"), "\r\n")
		return body, true
	}
	return trimmed, false
}

// toolOutputPreview returns the visible output window for a tool step.
// Successful finished tools show their first lines, while running or failed
// tools show their last lines so live progress and error summaries stay visible.
func toolOutputPreview(entry TranscriptEntry) (lines []string, hidden, total int, truncated bool) {
	output := strings.TrimSpace(entry.ToolOutput)
	if output == "" {
		return nil, 0, 0, false
	}
	body, isTruncated := splitTruncationNotice(output)
	if entry.ToolExpanded {
		outLines := strings.Split(output, "\n")
		return outLines, 0, len(outLines), isTruncated
	}
	if strings.TrimSpace(body) == "" {
		body = output
	}
	outLines := strings.Split(strings.TrimSpace(body), "\n")
	total = len(outLines)
	if total <= toolPreviewLineLimit {
		return outLines, 0, total, isTruncated
	}
	hasNonZeroExit := entry.ToolExitCode != nil && *entry.ToolExitCode != 0
	if entry.ToolRunning || entry.ToolFailed || hasNonZeroExit {
		return outLines[total-toolPreviewLineLimit:], total - toolPreviewLineLimit, total, isTruncated
	}
	return outLines[:toolPreviewLineLimit], total - toolPreviewLineLimit, total, isTruncated
}

func formatToolOutputHint(hidden, total int, expanded, truncated bool) string {
	if hidden > 0 {
		if truncated {
			return fmt.Sprintf("  + %d lines · truncated · click to expand (/detail)", hidden)
		}
		return fmt.Sprintf("  + %d lines · click to expand (/detail)", hidden)
	}
	if !expanded && truncated {
		return "  truncated · click to expand (/detail)"
	}
	if expanded && total > toolPreviewLineLimit {
		return fmt.Sprintf("  - collapse %d lines", total)
	}
	return ""
}

func toolDisplayKind(entry TranscriptEntry) string {
	name := strings.ToLower(strings.TrimSpace(entry.ToolName))
	if name == "glob" && strings.HasPrefix(entry.ToolCommand, "List ") {
		return "directory"
	}
	return name
}

func formatExploreOutputSummary(toolName, output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	more := false
	if len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last == "[end of results]" ||
			strings.HasPrefix(last, "[next_start_line=") ||
			strings.HasPrefix(last, "[next_offset=") {
			more = strings.Contains(last, "more=true")
			lines = lines[:len(lines)-1]
		}
	}
	// Strip trailing blank lines left after removing the pagination footer.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	plural := func(n int, singular, pluralForm string) string {
		if n == 1 {
			return singular
		}
		return pluralForm
	}
	plus := ""
	if more {
		plus = "+"
	}

	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "read_file":
		if rest, ok := strings.CutPrefix(trimmed, "Loaded "); ok {
			format, kind, ok := strings.Cut(rest, " ")
			if ok && (strings.HasPrefix(kind, "image (") || strings.HasPrefix(kind, "audio (") || strings.HasPrefix(kind, "video (")) {
				_, afterParen, _ := strings.Cut(kind, "(")
				if byteIdx := strings.Index(afterParen, " bytes)"); byteIdx > 0 {
					if n, err := strconv.Atoi(afterParen[:byteIdx]); err == nil {
						if n >= 1024 {
							return fmt.Sprintf("%s, %d KB", format, n/1024)
						}
						return fmt.Sprintf("%s, %d B", format, n)
					}
				}
			}
		}
		if len(lines) == 0 {
			return "empty"
		}
		return fmt.Sprintf("%d%s %s", len(lines), plus, plural(len(lines), "line", "lines"))
	case "directory":
		if len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "Directory is empty.") {
			return "empty"
		}
		return fmt.Sprintf("%d%s %s", len(lines), plus, plural(len(lines), "entry", "entries"))
	case "grep", "search_files":
		if len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "No matches.") {
			return "no matches"
		}
		files := make(map[string]struct{}, len(lines))
		for _, line := range lines {
			if colon := strings.IndexByte(line, ':'); colon > 0 {
				rest := line[colon+1:]
				if second := strings.IndexByte(rest, ':'); second > 0 {
					if _, err := strconv.Atoi(rest[:second]); err == nil {
						files[line[:colon]] = struct{}{}
					}
				}
			}
		}
		if len(files) > 0 {
			return fmt.Sprintf("%d%s %s in %d %s", len(lines), plus, plural(len(lines), "match", "matches"), len(files), plural(len(files), "file", "files"))
		}
		return fmt.Sprintf("%d%s %s", len(lines), plus, plural(len(lines), "match", "matches"))
	case "glob", "find_files":
		if len(lines) == 0 || (len(lines) == 1 && strings.TrimSpace(lines[0]) == "No matches.") {
			return "no matches"
		}
		return fmt.Sprintf("%d%s %s", len(lines), plus, plural(len(lines), "file", "files"))

	}
	return ""
}

func formatToolOutputLineCount(output string) string {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return ""
	}
	body, truncated := splitTruncationNotice(trimmed)
	if strings.TrimSpace(body) == "" {
		if truncated {
			return "truncated"
		}
		return ""
	}
	n := len(strings.Split(strings.TrimSpace(body), "\n"))
	suffix := ""
	if truncated {
		suffix = "+"
	}
	if n == 1 && !truncated {
		return "1 line"
	}
	return fmt.Sprintf("%d%s lines", n, suffix)
}

func toolActionLabel(entry TranscriptEntry, isFail, hasNonZeroExit bool) (action string, isSideEffect bool) {
	if entry.ToolSkipped {
		return "Skipped", true
	}
	if !entry.ToolRunning && isFail {
		if hasNonZeroExit {
			return fmt.Sprintf("Failed (exit %d)", *entry.ToolExitCode), true
		}
		return "Failed", true
	}

	name := toolDisplayKind(entry)
	if entry.ToolRunning {
		switch name {
		case "command", "run_command", "bash", "exec_command", "shell":
			return "Running", true
		case "read_file":
			return "Reading", false
		case "directory":
			return "Listing", false
		case "grep", "search_files":
			return "Searching", false
		case "glob", "find_files":
			return "Finding", false
		case "write_file":
			return "Writing", true
		case "edit_file", "replace_file_content", "apply_patch":
			return "Editing", true
		case "web_search":
			return "Searching web", true
		case "web_fetch":
			return "Fetching", true
		case "subagent":
			return "Delegating", true
		case "command_status":
			return "Checking", false
		case "command_stop":
			return "Stopping", true
		default:
			return "Calling", true
		}
	}

	switch name {
	case "command", "run_command", "bash", "exec_command", "shell":
		return "Ran", true
	case "read_file":
		return "Read", false
	case "directory":
		return "Listed", false
	case "grep", "search_files":
		return "Searched", false
	case "glob", "find_files":
		return "Found", false
	case "write_file":
		return "Added", true
	case "edit_file", "replace_file_content", "apply_patch":
		return "Edited", true
	case "web_search":
		return "Searched web", true
	case "web_fetch":
		return "Fetched", true
	case "subagent":
		return "Delegated", true
	case "command_status":
		return "Checked", false
	case "command_stop":
		return "Stopped", true
	default:
		return "Called", true
	}
}

func styleToolAction(action string, running, isFail, isSideEffect bool) string {
	th := activeTheme()
	switch {
	case isFail:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Bold(true).Render(action)
	case running:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render(action)
	case isSideEffect:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Bold(true).Render(action)
	default:
		return styleTextPrimary().Render(action)
	}
}

func toolTargetText(entry TranscriptEntry) string {
	commandStr := strings.TrimSpace(entry.ToolCommand)
	if commandStr == "" || commandStr == entry.ToolName || commandStr == entry.ToolName+" "+entry.ToolArgs {
		commandStr = formatToolSummary(entry.ToolName, entry.ToolArgs, "")
	}
	if entry.ToolSkipped && entry.ToolName == "glob" {
		if commandStr == "glob" {
			return commandStr
		}
		return "glob " + strings.TrimPrefix(strings.TrimPrefix(commandStr, "Find "), "List ")
	}
	switch toolDisplayKind(entry) {
	case "read_file":
		return strings.TrimPrefix(commandStr, "Read ")
	case "directory":
		return strings.TrimPrefix(commandStr, "List ")
	case "grep", "search_files":
		return strings.TrimPrefix(commandStr, "Search ")
	case "glob", "find_files":
		return strings.TrimPrefix(commandStr, "Find ")
	case "write_file":
		return strings.TrimPrefix(commandStr, "Write ")
	case "edit_file", "replace_file_content":
		return strings.TrimPrefix(commandStr, "Edit ")
	case "web_search":
		return strings.TrimPrefix(commandStr, "Web search ")
	case "web_fetch":
		return strings.TrimPrefix(commandStr, "Fetch ")
	case "subagent":
		return strings.TrimPrefix(commandStr, "Delegate ")
	default:
		return commandStr
	}
}

func renderExpandedRawCommandLines(entry TranscriptEntry, maxLineLen int) []string {
	if !entry.ToolExpanded || !strings.Contains(entry.ToolRawCommand, "\n") {
		return nil
	}
	rawLines := strings.Split(strings.ReplaceAll(strings.TrimSpace(entry.ToolRawCommand), "\r\n", "\n"), "\n")
	const maxCommandLines = 20
	limit := min(len(rawLines), maxCommandLines)
	out := make([]string, 0, limit+1)
	for i := 0; i < limit; i++ {
		out = append(out, "  "+styleTextPrimary().Render(sanitizeAndTruncateLine(rawLines[i], maxLineLen)))
	}
	if len(rawLines) > maxCommandLines {
		out = append(out, styleTextMuted().Render(fmt.Sprintf("  ... (+%d more command lines)", len(rawLines)-maxCommandLines)))
	}
	return out
}

// toolDurationBadge renders the muted duration suffix for one tool step.
// Running steps show live elapsed time so long commands are visibly moving;
// finished steps keep the final duration once it is meaningful.
func toolDurationBadge(entry TranscriptEntry) string {
	if entry.ToolRunning {
		if entry.ToolStartedAt.IsZero() {
			return ""
		}
		elapsed := time.Since(entry.ToolStartedAt)
		if elapsed < time.Second {
			return ""
		}
		return styleTextMuted().Render(" (" + formatDuration(elapsed) + ")")
	}
	if entry.ToolDuration >= 500*time.Millisecond {
		return styleTextMuted().Render(" (" + formatDuration(entry.ToolDuration) + ")")
	}
	return ""
}

// renderToolEntry renders standalone tool executions (commands, external calls, edits, and failed steps).
func renderToolEntry(entry TranscriptEntry, width int) string {
	th := activeTheme()
	hasNonZeroExit := entry.ToolExitCode != nil && *entry.ToolExitCode != 0
	isFail := entry.ToolFailed || hasNonZeroExit

	if !entry.ToolRunning && !isFail && len(entry.ToolChanges) > 0 {
		return renderFileChangesCard(entry, width)
	}

	var bullet string
	if entry.ToolRunning {
		bullet = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("⠋ ")
	} else if isFail {
		bullet = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Render("• ")
	} else {
		bullet = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Render("• ")
	}

	action, isSideEffect := toolActionLabel(entry, isFail, hasNonZeroExit)
	actionStyled := styleToolAction(action, entry.ToolRunning, isFail, isSideEffect)

	bgBadge := ""
	if entry.ToolBackground {
		bgBadge = styleTextMuted().Render(" [bg]")
	}
	durBadge := toolDurationBadge(entry)

	targetAvail := max(16, width-ansi.StringWidth(bullet)-ansi.StringWidth(action+" ")-ansi.StringWidth(bgBadge)-ansi.StringWidth(durBadge))
	targetText := sanitizeAndTruncateLine(toolTargetText(entry), targetAvail)
	targetStyled := styleTextPrimary().Render(targetText)
	header := bullet + actionStyled + " " + targetStyled + bgBadge + durBadge

	maxLineLen := max(20, width-6)
	bodyLines := renderExpandedRawCommandLines(entry, maxLineLen)

	output := strings.TrimSpace(entry.ToolOutput)
	if output == "" {
		if entry.ToolRunning {
			bodyLines = append(bodyLines, "  "+styleTextMuted().Render("└ Running"))
			return header + "\n" + strings.Join(bodyLines, "\n")
		}
		if entry.ToolExpanded {
			bodyLines = append(bodyLines, "  "+styleTextMuted().Render("└ (no output)"))
			return header + "\n" + strings.Join(bodyLines, "\n")
		}
		if len(bodyLines) == 0 {
			return header
		}
		return header + "\n" + strings.Join(bodyLines, "\n")
	}

	outStyle := styleTextMuted()
	if entry.ToolExpanded {
		outStyle = styleTextPrimary()
	}
	elbow := styleTextMuted().Render("└ ")
	outLines, hidden, total, isTruncated := toolOutputPreview(entry)
	for i, outLine := range outLines {
		line := sanitizeAndTruncateLine(outLine, maxLineLen)
		if i == 0 {
			bodyLines = append(bodyLines, "  "+elbow+outStyle.Render(line))
		} else {
			bodyLines = append(bodyLines, "    "+outStyle.Render(line))
		}
	}

	if hint := formatToolOutputHint(hidden, total, entry.ToolExpanded, isTruncated); hint != "" {
		bodyLines = append(bodyLines, "  "+styleTextMuted().Render(hint))
	}

	return header + "\n" + strings.Join(bodyLines, "\n")
}

// isCoreRoundKind returns true for primary execution step kinds (Tool, Reasoning).
func isCoreRoundKind(kind EntryKind) bool {
	return kind == KindTool || kind == KindReasoning
}

// isCompactExploreStep reports whether a step renders as a single compact read-only
// exploration line (Read / Listed / Searched / Found / Viewed) without preview output.
func isCompactExploreStep(e TranscriptEntry) bool {
	if e.Kind != KindTool || e.ToolSkipped || e.ToolExpanded || len(e.ToolChanges) > 0 {
		return false
	}
	hasNonZeroExit := e.ToolExitCode != nil && *e.ToolExitCode != 0
	return !e.ToolFailed && !hasNonZeroExit && isExploreTool(e.ToolName)
}

// isRoundMember checks whether entries[idx] belongs to a contiguous execution round.
// Mid-turn assistant narration preceding tool calls is contained inside the round,
// while final answers and question-answer cards stay standalone outside.
func isRoundMember(entries []TranscriptEntry, idx int) bool {
	if idx < 0 || idx >= len(entries) {
		return false
	}
	e := entries[idx]
	return isCoreRoundKind(e.Kind) || (e.Kind == KindAssistant && e.AssistantNarration)
}

// formatThoughtDuration formats reasoning durations with sub-10s tenths (e.g. "1.6s") like Grok Build.
func formatThoughtDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Second {
		ms := d.Milliseconds()
		if ms <= 0 {
			return "0.1s"
		}
		return fmt.Sprintf("%dms", ms)
	}
	if d < 10*time.Second {
		tenths := int(d.Round(100*time.Millisecond).Milliseconds()) / 100
		if tenths%10 == 0 {
			return fmt.Sprintf("%ds", tenths/10)
		}
		return fmt.Sprintf("%.1fs", float64(tenths)/10.0)
	}
	return formatDuration(d)
}

// summarizeToolRound aggregates a slice of round steps into a Grok Build summary string:
// e.g. "Explored 2 directories, 23 files, called 1 tool, ran 2 commands".
func summarizeToolRound(entries []TranscriptEntry) string {
	var (
		dirs            int
		files           int
		searches        int
		edits           int
		cmds            int
		otherTools      int
		subagents       int
		questions       int
		thoughts        int
		failedCount     int
		skipped         int
		totalThoughtDur time.Duration
	)

	for _, e := range entries {
		switch e.Kind {
		case KindReasoning:
			thoughts++
			totalThoughtDur += e.ReasoningDuration
		case KindSubagent:
			subagents++
		case KindTool:
			if e.ToolSkipped {
				skipped++
				continue
			}
			hasNonZeroExit := e.ToolExitCode != nil && *e.ToolExitCode != 0
			if e.ToolFailed || hasNonZeroExit {
				failedCount++
			}
			name := toolDisplayKind(e)
			if len(e.ToolChanges) > 0 {
				edits += len(e.ToolChanges)
				continue
			}
			switch name {
			case "directory":
				dirs++
			case "read_file":
				files++
			case "grep", "glob", "find_files", "search_files":
				searches++
			case "write_file", "edit_file", "replace_file_content", "apply_patch":
				edits++
			case "command", "run_command", "bash", "exec_command", "shell":
				cmds++
			case "ask_user_question", "ask_question", "ask_user":
				questions++
			case "subagent":
				subagents++
			default:
				otherTools++
			}
		}
	}

	plural := func(n int, singular, pluralForm string) string {
		if n == 1 {
			return fmt.Sprintf("1 %s", singular)
		}
		return fmt.Sprintf("%d %s", n, pluralForm)
	}

	var parts []string
	if dirs > 0 || files > 0 || searches > 0 {
		var exp []string
		if dirs > 0 {
			exp = append(exp, plural(dirs, "directory", "directories"))
		}
		if files > 0 {
			exp = append(exp, plural(files, "file", "files"))
		}
		if searches > 0 {
			exp = append(exp, plural(searches, "search", "searches"))
		}
		parts = append(parts, "Explored "+strings.Join(exp, ", "))
	}
	if edits > 0 {
		verb := "edited "
		if len(parts) == 0 {
			verb = "Edited "
		}
		parts = append(parts, verb+plural(edits, "file", "files"))
	}
	if otherTools > 0 {
		verb := "called "
		if len(parts) == 0 {
			verb = "Called "
		}
		parts = append(parts, verb+plural(otherTools, "tool", "tools"))
	}
	if cmds > 0 {
		verb := "ran "
		if len(parts) == 0 {
			verb = "Ran "
		}
		parts = append(parts, verb+plural(cmds, "command", "commands"))
	}
	if subagents > 0 {
		verb := "ran "
		if len(parts) == 0 {
			verb = "Ran "
		}
		parts = append(parts, verb+plural(subagents, "subagent", "subagents"))
	}
	if questions > 0 {
		verb := "asked "
		if len(parts) == 0 {
			verb = "Asked "
		}
		parts = append(parts, verb+plural(questions, "question", "questions"))
	}

	if skipped > 0 {
		verb := "skipped "
		if len(parts) == 0 {
			verb = "Skipped "
		}
		parts = append(parts, verb+plural(skipped, "call", "calls"))
	}
	summary := strings.Join(parts, ", ")
	if summary == "" {
		if thoughts > 0 {
			if dur := formatThoughtDuration(totalThoughtDur); dur != "" {
				summary = "Thought for " + dur
			} else {
				summary = "Thought"
			}
		} else {
			summary = fmt.Sprintf("Executed %d step(s)", len(entries))
		}
	}
	if failedCount > 0 {
		summary += fmt.Sprintf(" (%d failed)", failedCount)
	}
	return summary
}

// summarizeCollapsedToolRound renders a specific summary for single-tool rounds
// and appends changed file highlights on multi-step rounds so collapsed tasks
// remain informative at a glance.
func summarizeCollapsedToolRound(entries []TranscriptEntry) string {
	var (
		toolCount      int
		reasoningCount int
		singleTool     *TranscriptEntry
	)
	for i := range entries {
		switch entries[i].Kind {
		case KindTool:
			toolCount++
			if toolCount == 1 {
				singleTool = &entries[i]
			}
		case KindReasoning:
			reasoningCount++
		}
	}
	if toolCount == 1 && reasoningCount == 0 && singleTool != nil {
		e := *singleTool
		hasNonZeroExit := e.ToolExitCode != nil && *e.ToolExitCode != 0
		isFail := e.ToolFailed || hasNonZeroExit
		if !e.ToolRunning && !isFail && len(e.ToolChanges) > 0 {
			ch := e.ToolChanges[0]
			adds, dels := fileChangeCounts(ch)
			actionWord := fileChangeActionWord(e, ch, adds, dels)
			return fmt.Sprintf("%s %s (+%d -%d)", actionWord, terminaltext.Sanitize(ch.Path), adds, dels)
		}
		action, _ := toolActionLabel(e, isFail, hasNonZeroExit)
		target := toolTargetText(e)
		line := strings.TrimSpace(action + " " + target)
		if e.ToolBackground {
			line += " [bg]"
		}
		if e.ToolSkipped {
			if e.ToolOutput != "" {
				line += " · " + sanitizeAndTruncateLine(e.ToolOutput, 60)
			}
		} else if isExploreTool(e.ToolName) && !e.ToolRunning && !isFail {
			if stat := formatExploreOutputSummary(toolDisplayKind(e), e.ToolOutput); stat != "" {
				line += " · " + stat
			}
		}
		return line
	}

	summary := summarizeToolRound(entries)
	var files []string
	seenFiles := make(map[string]struct{})
	totalAdds, totalDels := 0, 0
	for _, e := range entries {
		if e.Kind != KindTool || len(e.ToolChanges) == 0 {
			continue
		}
		for _, ch := range e.ToolChanges {
			adds, dels := fileChangeCounts(ch)
			totalAdds += adds
			totalDels += dels
			base := terminaltext.Sanitize(filepath.Base(strings.TrimSpace(ch.Path)))
			if base == "" || base == "." {
				continue
			}
			if _, ok := seenFiles[base]; !ok {
				seenFiles[base] = struct{}{}
				files = append(files, base)
			}
		}
	}
	if len(files) > 0 {
		shown := files
		extra := ""
		if len(files) > 2 {
			shown = files[:2]
			extra = fmt.Sprintf(" +%d", len(files)-2)
		}
		fileSuffix := fmt.Sprintf(" · %s%s (+%d -%d)", strings.Join(shown, ", "), extra, totalAdds, totalDels)
		if idx := strings.LastIndex(summary, " ("); idx > 0 && strings.HasSuffix(summary, " failed)") {
			summary = summary[:idx] + fileSuffix + summary[idx:]
		} else {
			summary += fileSuffix
		}
	}
	return summary
}

// renderCollapsedToolRound renders a completed tool round as a clean single-line summary.
func renderCollapsedToolRound(entries []TranscriptEntry, width int) string {
	th := activeTheme()
	summary := summarizeCollapsedToolRound(entries)
	chevron := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Bold(true).Render("› ")
	summaryStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Render(
		sanitizeAndTruncateLine(summary, max(20, width-4)),
	)
	return chevron + summaryStyled
}

// renderExpandedToolRound renders an expanded or live tool round with a vertical `│ ` rail
// and returns the rendered string along with relative line ranges (header + each child item).
func renderExpandedToolRound(entries []TranscriptEntry, startIdx int, live bool, width int) (string, []entryLineRange) {
	th := activeTheme()
	summary := summarizeToolRound(entries)

	var icon, summaryStyled string
	if live {
		icon = lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("⠋ ")
		summaryStyled = styleTextPrimary().Render(sanitizeAndTruncateLine(summary, max(20, width-4)))
	} else {
		icon = lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Bold(true).Render("⌄ ")
		summaryStyled = styleTextPrimary().Bold(true).Render(sanitizeAndTruncateLine(summary, max(20, width-4)))
	}
	headerLine := icon + summaryStyled

	var allLines []string
	allLines = append(allLines, headerLine)

	ranges := make([]entryLineRange, 0, len(entries)+2)
	ranges = append(ranges, entryLineRange{
		EntryIndex:    startIdx,
		StartLine:     0,
		EndLine:       0,
		IsRoundHeader: true,
	})

	bar := lipgloss.NewStyle().Foreground(lipgloss.Color(th.Border)).Render("│ ")
	barSpacer := lipgloss.NewStyle().Foreground(lipgloss.Color(th.Border)).Render("│")
	childWidth := max(20, width-4)

	for k, entry := range entries {
		if k > 0 && !(isCompactExploreStep(entries[k-1]) && isCompactExploreStep(entry)) {
			allLines = append(allLines, barSpacer)
		}
		childBlock := renderRoundChildEntry(entry, childWidth)
		childLines := strings.Split(childBlock, "\n")
		childStart := len(allLines)
		for _, cl := range childLines {
			allLines = append(allLines, bar+cl)
		}
		childEnd := len(allLines) - 1
		ranges = append(ranges, entryLineRange{
			EntryIndex:    startIdx + k,
			StartLine:     childStart,
			EndLine:       childEnd,
			IsRoundHeader: false,
		})
	}

	// A finished round can be collapsed from its bottom edge as well as its header.
	if !live {
		if len(entries) > 0 {
			allLines = append(allLines, barSpacer)
		}
		footerLine := len(allLines)
		allLines = append(allLines, bar+styleTextMuted().Render("⌃ Show less"))
		ranges = append(ranges, entryLineRange{
			EntryIndex:    startIdx,
			StartLine:     footerLine,
			EndLine:       footerLine,
			IsRoundFooter: true,
		})
	}

	return strings.Join(allLines, "\n"), ranges
}

// renderRoundChildEntry renders an individual step inside an expanded tool round tree.
// Tool steps show a compact three-line output preview by default; clicking expands the
// full output through ToolExpanded, and reasoning/subagent steps use their own toggles.
func renderRoundChildEntry(entry TranscriptEntry, width int) string {
	th := activeTheme()
	mutedChevron := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Render("› ")
	openChevron := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextPrimary)).Bold(true).Render("⌄ ")
	runSpinner := lipgloss.NewStyle().Foreground(lipgloss.Color(th.AccentBlue)).Bold(true).Render("⠋ ")

	switch entry.Kind {
	case KindReasoning:
		durStr := formatThoughtDuration(entry.ReasoningDuration)
		var label string
		if entry.ReasoningLive {
			if durStr != "" {
				label = fmt.Sprintf("Thinking... (%s)", durStr)
			} else {
				label = "Thinking"
			}
		} else {
			if durStr != "" {
				label = fmt.Sprintf("Thought for %s", durStr)
			} else {
				label = "Thought"
			}
		}
		prefix := mutedChevron
		if entry.ReasoningLive {
			prefix = runSpinner
		} else if entry.ReasoningExpanded {
			prefix = openChevron
		}
		header := prefix + lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Italic(true).Render(label)
		bodyText := strings.TrimSpace(entry.Text)
		if (!entry.ReasoningExpanded && !entry.ReasoningLive) || bodyText == "" {
			return header
		}
		wrapped := renderMarkdown(bodyText, max(20, width-4))
		var out []string
		out = append(out, header)
		for _, l := range strings.Split(wrapped, "\n") {
			out = append(out, "  "+l)
		}
		return strings.Join(out, "\n")

	case KindSubagent:
		name := entry.AgentName
		if name == "" {
			name = entry.AgentID
		}
		prefix := mutedChevron
		if entry.SubagentRunning {
			prefix = runSpinner
		} else if entry.SubagentExpanded {
			prefix = openChevron
		}
		action := lipgloss.NewStyle().Foreground(lipgloss.Color(th.TextMuted)).Render("Subagent ")
		nameStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.PlanPurple)).Bold(true).Render(terminaltext.Sanitize(name))
		roleStyled := ""
		if entry.AgentRole != "" {
			roleStyled = styleTextMuted().Render(" (" + terminaltext.Sanitize(entry.AgentRole) + ")")
		}
		durStyled := ""
		if !entry.SubagentRunning && entry.SubagentDuration > 0 {
			durStyled = styleTextMuted().Render(" · " + formatDuration(entry.SubagentDuration))
		}
		header := prefix + action + nameStyled + roleStyled + durStyled
		if entry.SubagentExpanded && entry.SubagentRunning {
			header += styleTextMuted().Render(" (live output below; click to collapse)")
		} else if entry.SubagentExpanded && strings.TrimSpace(entry.Text) != "" {
			rendered := renderMarkdown(strings.TrimSpace(entry.Text), max(20, width-4))
			var out []string
			out = append(out, header)
			for _, l := range strings.Split(rendered, "\n") {
				out = append(out, "  "+l)
			}
			return strings.Join(out, "\n")
		}
		if strings.TrimSpace(entry.SubagentPreview) != "" {
			preview := sanitizeAndTruncateLine(strings.TrimSpace(entry.SubagentPreview), max(20, width-6))
			return header + "\n  " + styleTextMuted().Render(preview)
		}
		return header

	case KindTool:
		hasNonZeroExit := entry.ToolExitCode != nil && *entry.ToolExitCode != 0
		isFail := entry.ToolFailed || hasNonZeroExit

		var prefix string
		switch {
		case entry.ToolRunning:
			prefix = runSpinner
		case entry.ToolExpanded:
			prefix = openChevron
		case isFail:
			prefix = lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Render("• ")
		default:
			prefix = mutedChevron
		}

		// File changes (Added / Edited / Deleted): Level-1 drawer when collapsed, full diff when expanded.
		if !entry.ToolRunning && !isFail && len(entry.ToolChanges) > 0 {
			ch := entry.ToolChanges[0]
			adds, dels := fileChangeCounts(ch)
			actionWord := fileChangeActionWord(entry, ch, adds, dels)
			actionStyled := styleToolAction(actionWord, false, false, true)
			pathStyled := styleTextPrimary().Render(terminaltext.Sanitize(ch.Path))
			addStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.SuccessGreen)).Render(fmt.Sprintf("+%d", adds))
			delStyled := lipgloss.NewStyle().Foreground(lipgloss.Color(th.FailureRed)).Render(fmt.Sprintf("-%d", dels))
			header := fmt.Sprintf("%s%s %s (%s %s)", prefix, actionStyled, pathStyled, addStyled, delStyled)

			if !entry.ToolExpanded {
				return header
			}

			card := renderFileChangesCard(entry, max(20, width-4))
			cardLines := strings.Split(card, "\n")
			out := []string{header}
			for i := 1; i < len(cardLines); i++ {
				out = append(out, "  "+cardLines[i])
			}
			return strings.Join(out, "\n")
		}

		actionWord, isSideEffect := toolActionLabel(entry, isFail, hasNonZeroExit)
		actionStyled := styleToolAction(actionWord, entry.ToolRunning, isFail, isSideEffect)

		bgBadge := ""
		if entry.ToolBackground {
			bgBadge = styleTextMuted().Render(" [bg]")
		}
		durBadge := toolDurationBadge(entry)

		// Collapsed steps (running or finished) inside an expanded round render as clean 1-line Level-1 drawers.
		if !isFail && !entry.ToolExpanded {
			summary := ""
			if entry.ToolSkipped {
				summary = sanitizeAndTruncateLine(entry.ToolOutput, min(60, width/2))
			} else if isExploreTool(entry.ToolName) {
				summary = formatExploreOutputSummary(toolDisplayKind(entry), entry.ToolOutput)
			} else {
				summary = formatToolOutputLineCount(entry.ToolOutput)
			}
			summaryBadge := ""
			if summary != "" {
				summaryBadge = styleTextMuted().Render(" · " + summary)
			}
			targetAvail := max(16, width-ansi.StringWidth(prefix)-ansi.StringWidth(actionWord+" ")-ansi.StringWidth(bgBadge)-ansi.StringWidth(summaryBadge)-ansi.StringWidth(durBadge))
			targetText := sanitizeAndTruncateLine(toolTargetText(entry), targetAvail)
			targetStyled := styleTextPrimary().Render(targetText)
			return prefix + actionStyled + " " + targetStyled + bgBadge + summaryBadge + durBadge
		}

		targetAvail := max(16, width-ansi.StringWidth(prefix)-ansi.StringWidth(actionWord+" ")-ansi.StringWidth(bgBadge)-ansi.StringWidth(durBadge))
		targetText := sanitizeAndTruncateLine(toolTargetText(entry), targetAvail)
		targetStyled := styleTextPrimary().Render(targetText)
		header := prefix + actionStyled + " " + targetStyled + bgBadge + durBadge

		maxLineLen := max(20, width-6)
		detailLines := []string{header}
		detailLines = append(detailLines, renderExpandedRawCommandLines(entry, maxLineLen)...)

		output := strings.TrimSpace(entry.ToolOutput)
		if output == "" {
			if entry.ToolRunning {
				detailLines = append(detailLines, "  "+styleTextMuted().Render("└ Running"))
				return strings.Join(detailLines, "\n")
			}
			if entry.ToolExpanded {
				detailLines = append(detailLines, "  "+styleTextMuted().Render("└ (no output)"))
				return strings.Join(detailLines, "\n")
			}
			return strings.Join(detailLines, "\n")
		}

		outStyle := styleTextMuted()
		if entry.ToolExpanded {
			outStyle = styleTextPrimary()
		}
		elbow := styleTextMuted().Render("└ ")
		outLines, hidden, total, isTruncated := toolOutputPreview(entry)
		for i, outLine := range outLines {
			line := sanitizeAndTruncateLine(outLine, maxLineLen)
			if i == 0 {
				detailLines = append(detailLines, "  "+elbow+outStyle.Render(line))
			} else {
				detailLines = append(detailLines, "    "+outStyle.Render(line))
			}
		}
		if hint := formatToolOutputHint(hidden, total, entry.ToolExpanded, isTruncated); hint != "" {
			detailLines = append(detailLines, "  "+styleTextMuted().Render(hint))
		}
		return strings.Join(detailLines, "\n")
	}

	return renderEntry(entry, width)
}

// formatDuration formats elapsed duration into natural human-readable units:
// - "12s" for seconds
// - "1m 24s" or "16m 40s" for minutes and seconds
// - "1h 5m 2s" for hours
func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	totalSecs := int(d.Seconds())
	if totalSecs <= 0 {
		return "0s"
	}
	if totalSecs < 60 {
		return fmt.Sprintf("%ds", totalSecs)
	}
	hours := totalSecs / 3600
	minutes := (totalSecs % 3600) / 60
	seconds := totalSecs % 60
	if hours > 0 {
		if seconds > 0 {
			return fmt.Sprintf("%dh %dm %ds", hours, minutes, seconds)
		}
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	if seconds > 0 {
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	}
	return fmt.Sprintf("%dm", minutes)
}
