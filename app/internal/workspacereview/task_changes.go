package workspacereview

import (
	"fmt"

	"github.com/afterlune/lune/app/internal/taskdiff"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

func TaskSummary(p taskdiff.Page) string {
	if p.ExecutionID == "" {
		return "No task recorded."
	}
	msg := "Task " + terminaltext.Sanitize(p.ExecutionID) + " · " + terminaltext.Sanitize(p.Status) + " · Built-in workspace file writes only. Shell and child tasks excluded."
	if p.Unverified {
		msg += " Some writes are unverified."
	}
	if len(p.Files) == 0 {
		msg += " No recorded net changes."
	}
	return msg
}

func TaskFileLines(f taskdiff.File) []string {
	if f.Omitted == "mixed" {
		return []string{"Mixed sources. No attributable net diff."}
	}
	if f.Omitted != "" {
		return []string{fmt.Sprintf("%s · Preview unavailable (%s)", f.Kind, f.Omitted)}
	}
	lines := []string{f.Kind}
	if f.Truncated {
		lines[0] += " · Preview truncated"
	}
	old, next := 0, 0
	for _, line := range f.Lines {
		if line.OldLine > old+1 || line.NewLine > next+1 {
			lines = append(lines, "@@ … @@")
		}
		prefix := " "
		if line.Kind == "added" {
			prefix = "+"
		} else if line.Kind == "removed" {
			prefix = "-"
		}
		lines = append(lines, fmt.Sprintf("%s%5d %5d  %s", prefix, line.OldLine, line.NewLine, terminaltext.Sanitize(line.Text)))
		old, next = max(old, line.OldLine), max(next, line.NewLine)
	}
	return lines
}
