package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/assistanttext"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	tuiMarkdown "github.com/afterlune/lune/app/internal/tui/markdown"
)

// transcriptFromHistory restores conversation transcript entries from stored JSON history.
func transcriptFromHistory(history json.RawMessage) []TranscriptEntry {
	if len(history) == 0 || string(history) == "null" {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(history, &items); err != nil {
		return nil
	}
	var entries []TranscriptEntry
	commands := make(map[string]string)
	for i, item := range items {
		var value struct {
			Status    string          `json:"status"`
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Name      string          `json:"name"`
			CallID    string          `json:"call_id"`
			Arguments json.RawMessage `json:"arguments"`
			Content   json.RawMessage `json:"content"`
			Output    json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(item, &value); err != nil {
			continue
		}
		switch value.Type {
		case "message":
			text := messageContentText(value.Content)
			if text == "" {
				continue
			}
			kind := KindAssistant
			if value.Role == "user" {
				kind = KindUser
			}
			if kind == KindAssistant && strings.Contains(text, "<proposed_plan>") {
				planText, surrounding := tuiMarkdown.ExtractProposedPlan(text)
				appendSegment := func(suffix string, kind EntryKind, body string) {
					if strings.TrimSpace(body) != "" {
						entries = append(entries, TranscriptEntry{
							ID: fmt.Sprintf("hist-%d-%s", i, suffix), Kind: kind,
							Text: body, Timestamp: time.Now(),
						})
					}
				}
				if tuiMarkdown.HasPlanContent(planText) {
					stream := tuiMarkdown.SplitProposedPlanStream(text)
					appendSegment("before-plan", KindAssistant, stream.Before)
					appendSegment("plan", KindPlan, planText)
					appendSegment("after-plan", KindAssistant, stream.After)
				} else {
					stream := tuiMarkdown.SplitProposedPlanStream(text)
					if stream.Found && stream.Complete && strings.TrimSpace(surrounding) == "" {
						surrounding = unusablePlanMessage
					}
					appendSegment("assistant", KindAssistant, surrounding)
				}
				continue
			}
			if kind == KindAssistant {
				text = tuiMarkdown.CleanProposedPlanTags(text)
			}
			entries = append(entries, TranscriptEntry{
				ID:        fmt.Sprintf("hist-%d", i),
				Kind:      kind,
				Text:      text,
				Timestamp: time.Now(),
			})
		case "function_call", "custom_tool_call":
			if strings.EqualFold(value.Name, "select_tool_category") {
				continue
			}
			args := string(value.Arguments)
			if len(args) > 0 && args[0] == '"' {
				var unquoted string
				if json.Unmarshal(value.Arguments, &unquoted) == nil {
					args = unquoted
				}
			}
			callID := value.CallID
			if callID == "" {
				callID = fmt.Sprintf("hist-tool-%d", i)
			}
			rawCmd := ""
			if isCommandToolName(value.Name) {
				if c := commandRawFromArgs(args); strings.Contains(c, "\n") {
					rawCmd = c
				}
			}
			entries = append(entries, TranscriptEntry{
				ID:             fmt.Sprintf("hist-tool-%d", i),
				Kind:           KindTool,
				ToolCallID:     callID,
				ToolName:       value.Name,
				ToolArgs:       args,
				ToolCommand:    formatToolSummary(value.Name, args, ""),
				ToolRawCommand: rawCmd,
				ToolBackground: commandBackgroundFromArgs(args),
				Timestamp:      time.Now(),
			})
		case "function_call_output", "custom_tool_call_output":
			outText := extractToolOutputString(value.Output)
			for j := len(entries) - 1; j >= 0; j-- {
				entry := &entries[j]
				if entry.Kind != KindTool {
					continue
				}
				if value.CallID != "" && entry.ToolCallID != value.CallID || value.CallID == "" && entry.ToolOutput != "" {
					continue
				}
				if value.Status == publicmodel.ToolCallSkipped {
					entry.ToolSkipped = true
					entry.ToolOutput = outText
				} else {
					applyHistoricalToolOutput(entry, outText, commands)
				}
				break
			}
		}
	}
	markHistoricalNarrations(entries)
	return entries
}

// markHistoricalNarrations flags assistant messages that precede a tool call in the same
// turn so resumed sessions collapse mid-turn commentary inside the execution round.
func markHistoricalNarrations(entries []TranscriptEntry) {
	hasFollowingTool := false
	for i := len(entries) - 1; i >= 0; i-- {
		switch entries[i].Kind {
		case KindTool:
			hasFollowingTool = true
		case KindAssistant:
			if hasFollowingTool {
				entries[i].AssistantNarration = true
			}
		case KindReasoning:
			// Reasoning stays in the same execution segment.
		default:
			hasFollowingTool = false
		}
	}
}

func applyHistoricalToolOutput(entry *TranscriptEntry, outText string, commands map[string]string) {
	if entry == nil {
		return
	}
	if isCommandToolName(entry.ToolName) || isCommandControlToolName(entry.ToolName) {
		var cmdOut publictool.CommandOutput
		if err := json.Unmarshal([]byte(outText), &cmdOut); err == nil &&
			(cmdOut.Command.Command != "" || cmdOut.Command.Status != "" || cmdOut.Command.ID != "") {
			entry.ToolOutput = cmdOut.Output
			entry.ToolStatus = cmdOut.Command.Status
			entry.ToolExitCode = cmdOut.Command.ExitCode
			if cmdOut.Command.Background {
				entry.ToolBackground = true
			}
			if cmdOut.Command.Status == publictool.CommandFailed ||
				cmdOut.Command.Status == publictool.CommandTimedOut ||
				(cmdOut.Command.ExitCode != nil && *cmdOut.Command.ExitCode != 0) {
				entry.ToolFailed = true
			}
			// Command text belongs to the call. Resolve later status/stop
			// results from the same transcript, without querying live jobs.
			if isCommandToolName(entry.ToolName) {
				cmdOut.Command.Command = commandRawFromArgs(entry.ToolArgs)
				if id := cmdOut.Command.ID; id != "" {
					commands[id] = cmdOut.Command.Command
				}
			} else {
				var args struct {
					ID string `json:"command_id"`
				}
				if json.Unmarshal([]byte(entry.ToolArgs), &args) == nil {
					cmdOut.Command.Command = commands[args.ID]
				}
			}
			if c := strings.TrimSpace(cmdOut.Command.Command); c != "" {
				if entry.ToolCommand == "" || entry.ToolCommand == entry.ToolName || isCommandControlToolName(entry.ToolName) {
					entry.ToolCommand = formatCommandInline(c)
				}
				if isCommandToolName(entry.ToolName) && strings.Contains(cmdOut.Command.Command, "\n") && entry.ToolRawCommand == "" {
					entry.ToolRawCommand = cmdOut.Command.Command
				}
			}
			return
		}
	}
	entry.ToolOutput = outText
}

func isTrivialGreeting(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	s = strings.Trim(s, " \t\r\n!?.。,，~`'\"！？；：、～…")
	switch s {
	case "你好", "您好", "hi", "hello", "hey", "halo", "hola", "hi there", "hello there",
		"早上好", "中午好", "下午好", "晚上好", "早", "早安", "午安", "晚安",
		"在吗", "在不在", "hi lune", "hello lune", "你好lune", "你好 lune":
		return true
	}
	return false
}

func deriveSessionTitleFromEntries(entries []TranscriptEntry) string {
	var fallback string
	for _, entry := range entries {
		if entry.Kind == KindUser && strings.TrimSpace(entry.Text) != "" {
			title := deriveSessionTitleText(entry.Text)
			if title == "" {
				continue
			}
			if !isTrivialGreeting(entry.Text) {
				return title
			}
			if fallback == "" {
				fallback = title
			}
		}
	}
	return fallback
}

func deriveSessionTitleText(text string) string {
	line := strings.TrimSpace(text)
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if line == "" {
		return ""
	}
	return truncateString(line, 40)
}

func extractResponseText(response json.RawMessage) string {
	text, _ := assistanttext.Extract(response)
	return text
}

func extractToolOutputString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			var part struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(p, &part) == nil && part.Text != "" {
				b.WriteString(part.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	var obj struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Text != "" {
		return obj.Text
	}
	return string(raw)
}

func messageContentText(content json.RawMessage) string {
	return assistanttext.ContentText(content, true)
}
