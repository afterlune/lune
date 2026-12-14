package tui

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	core "github.com/afterlune/lune/core"
)

func isLeadMainUsage(agentID string, purpose core.UsagePurpose) bool {
	agentID = strings.TrimSpace(agentID)
	if agentID != "" && agentID != "lead" {
		return false
	}
	return purpose == "" || purpose == core.UsagePurposeMain
}

func latestLeadUsageRecord(records []core.UsageRecord) (core.UsageRecord, bool) {
	for i := len(records) - 1; i >= 0; i-- {
		record := records[i]
		if isLeadMainUsage(record.AgentID, record.Purpose) {
			return record, true
		}
	}
	return core.UsageRecord{}, false
}

// formatToolSummary parses raw JSON tool arguments into a concise human-readable command summary.
func formatToolSummary(toolName, rawArgs, workspace string) string {
	name := strings.TrimSpace(toolName)
	argsText := strings.TrimSpace(rawArgs)
	if argsText == "" || argsText == "{}" || argsText == "null" {
		return displayToolName(name)
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(argsText), &args); err != nil {
		return cleanToolInline(displayToolName(name) + " " + argsText)
	}

	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
	intField := func(keys ...string) (int, bool) {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				switch n := v.(type) {
				case float64:
					return int(n), true
				case int:
					return n, true
				}
			}
		}
		return 0, false
	}

	relPath := func(p string) string {
		if p == "" {
			return ""
		}
		if workspace != "" && filepath.IsAbs(p) {
			if rel, err := filepath.Rel(workspace, p); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}
		return filepath.ToSlash(p)
	}

	switch strings.ToLower(name) {
	case "command", "run_command", "bash", "exec_command", "shell":
		if cmd := strField("command", "cmd"); cmd != "" {
			return formatCommandInline(cmd)
		}
	case "command_status":
		id := shortCommandID(strField("command_id", "id"))
		cursor, hasCursor := intField("cursor")
		if id != "" && hasCursor && cursor > 0 {
			return fmt.Sprintf("command %s (cursor %d)", id, cursor)
		}
		if id != "" {
			return "command " + id
		}
		return "command"
	case "command_stop":
		if id := shortCommandID(strField("command_id", "id")); id != "" {
			return "command " + id
		}
		return "command"
	case "read_file":
		if p := relPath(strField("path", "file_path", "file")); p != "" {
			start, okStart := intField("start_line", "offset", "startLine")
			end, okEnd := intField("end_line", "endLine")
			limit, okLimit := intField("limit")
			if okStart && okEnd && end >= start && start > 0 {
				return fmt.Sprintf("Read %s (L%d-%d)", p, start, end)
			}
			if okStart && okLimit && limit > 0 && start > 0 {
				return fmt.Sprintf("Read %s (L%d-%d)", p, start, start+limit-1)
			}
			return "Read " + p
		}
	case "read_image":
		if p := relPath(strField("path", "file_path", "file")); p != "" {
			return "Viewed image " + p
		}
	case "write_file":
		if p := relPath(strField("path", "file_path", "file")); p != "" {
			return "Write " + p
		}
	case "edit_file", "replace_file_content":
		if p := relPath(strField("path", "file_path", "file")); p != "" {
			return "Edit " + p
		}
	case "list_dir":
		p := relPath(strField("path", "dir", "directory"))
		if p == "" {
			p = "."
		}
		return "List " + p
	case "glob", "find_files":
		pat := strField("pattern", "glob", "query")
		p := relPath(strField("path", "dir"))
		if pat != "" && p != "" && p != "." {
			return fmt.Sprintf("Find %s in %s", pat, p)
		}
		if pat != "" {
			return "Find " + pat
		}
	case "grep", "search_files":
		pat := strField("pattern", "query", "regex")
		p := relPath(strField("path", "dir", "include"))
		if pat != "" && p != "" && p != "." {
			return fmt.Sprintf("Search %q in %s", pat, p)
		}
		if pat != "" {
			return fmt.Sprintf("Search %q", pat)
		}
	case "web_search":
		if q := strField("query", "q"); q != "" {
			return fmt.Sprintf("%q", q)
		}
	case "web_fetch":
		if rawURL := strField("url"); rawURL != "" {
			if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
				return u.Host + u.Path
			}
			return rawURL
		}
	case "delegate_team":
		if tasks, ok := args["tasks"].([]any); ok && len(tasks) > 0 {
			if len(tasks) == 1 {
				return "1 subagent"
			}
			return fmt.Sprintf("%d subagents", len(tasks))
		}
		return "subagent team"
	}

	return formatGenericToolSummary(name, args)
}

func isCommandToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "command", "run_command", "bash", "exec_command", "shell":
		return true
	default:
		return false
	}
}

func isCommandControlToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "command_status", "command_stop":
		return true
	default:
		return false
	}
}

func commandBackgroundFromArgs(rawArgs string) bool {
	argsText := strings.TrimSpace(rawArgs)
	if argsText == "" || argsText == "{}" || argsText == "null" {
		return false
	}
	var args struct {
		Background bool `json:"background"`
	}
	if err := json.Unmarshal([]byte(argsText), &args); err != nil {
		return false
	}
	return args.Background
}

func commandRawFromArgs(rawArgs string) string {
	argsText := strings.TrimSpace(rawArgs)
	if argsText == "" || argsText == "{}" || argsText == "null" {
		return ""
	}
	var args struct {
		Command string `json:"command"`
		Cmd     string `json:"cmd"`
	}
	if err := json.Unmarshal([]byte(argsText), &args); err != nil {
		return ""
	}
	if strings.TrimSpace(args.Command) != "" {
		return strings.TrimSpace(args.Command)
	}
	return strings.TrimSpace(args.Cmd)
}

func shortCommandID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func displayToolName(name string) string {
	name = strings.TrimSpace(name)
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		if server, tool, ok := strings.Cut(rest, "__"); ok && server != "" && tool != "" {
			return server + "/" + tool
		}
	}
	return name
}

func formatGenericToolSummary(name string, args map[string]any) string {
	display := displayToolName(name)
	if len(args) == 0 {
		return display
	}

	priority := map[string]int{
		"query": 1, "q": 2, "path": 3, "file": 4, "file_path": 5,
		"url": 6, "topic": 7, "title": 8, "id": 9, "name": 10,
		"command": 11, "pattern": 12, "type": 13, "scope": 14,
		"limit": 15, "offset": 16,
	}

	keys := make([]string, 0, len(args))
	for k, v := range args {
		if isEmptyToolArgValue(v) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return display
	}

	sort.Slice(keys, func(i, j int) bool {
		pi, okI := priority[strings.ToLower(keys[i])]
		pj, okJ := priority[strings.ToLower(keys[j])]
		if okI && okJ && pi != pj {
			return pi < pj
		}
		if okI != okJ {
			return okI
		}
		return keys[i] < keys[j]
	})

	const maxPairs = 3
	shown := make([]string, 0, min(maxPairs, len(keys)))
	for i := 0; i < len(keys) && i < maxPairs; i++ {
		k := keys[i]
		shown = append(shown, fmt.Sprintf("%s=%s", k, formatToolArgValue(args[k])))
	}
	summary := display + " · " + strings.Join(shown, ", ")
	if len(keys) > maxPairs {
		summary += fmt.Sprintf(" +%d more", len(keys)-maxPairs)
	}
	return summary
}

func isEmptyToolArgValue(v any) bool {
	if v == nil {
		return true
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val) == ""
	case []any:
		return len(val) == 0
	case map[string]any:
		return len(val) == 0
	default:
		return false
	}
}

func formatToolArgValue(v any) string {
	switch val := v.(type) {
	case string:
		cleaned := cleanToolInline(val)
		runes := []rune(cleaned)
		if len(runes) > 32 {
			cleaned = string(runes[:31]) + "…"
		}
		return fmt.Sprintf("%q", cleaned)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case []any:
		return fmt.Sprintf("[%d items]", len(val))
	case map[string]any:
		return "{...}"
	default:
		return cleanToolInline(fmt.Sprintf("%v", val))
	}
}

func formatCommandInline(cmd string) string {
	normalized := strings.ReplaceAll(cmd, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")
	nonEmpty := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	first := cleanToolInline(nonEmpty[0])
	if len(nonEmpty) > 1 {
		return fmt.Sprintf("%s (+%d lines)", first, len(nonEmpty)-1)
	}
	return first
}

func hasToolSummaryArguments(toolName, rawArgs, summary string) bool {
	args := strings.TrimSpace(rawArgs)
	if args == "" || args == "null" || args == "{}" {
		return false
	}
	summary = strings.TrimSpace(summary)
	return summary != "" && summary != strings.TrimSpace(toolName) && summary != displayToolName(toolName)
}

func cleanToolInline(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
