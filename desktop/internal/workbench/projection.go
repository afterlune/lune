package workbench

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo/ui"
)

type message struct {
	key, role, execution, streamID string
	narration                      bool
	offset                         int
	text                           *ui.Signal[string]
	done                           *ui.Signal[bool]
	files                          []attachment
	tools                          []*toolCall
}
type toolCall struct {
	id, invocation, name, args, output, outcome string
}
type part struct {
	Type, Text, Refusal string
	URL                 string `json:"image_url"`
}

func content(raw json.RawMessage) string {
	text, _ := parts(raw, false)
	return text
}

func parts(raw json.RawMessage, files bool) (string, []attachment) {
	if len(raw) == 0 {
		return "", nil
	}
	var str string
	if raw[0] == '"' {
		_ = json.Unmarshal(raw, &str)
		return str, nil
	}
	var items []part
	if json.Unmarshal(raw, &items) != nil {
		return "", nil
	}
	var lines []string
	var attachments []attachment
	for i, p := range items {
		if files && strings.HasPrefix(p.Text, "Attachment: ") {
			label, body, hasBody := strings.Cut(strings.TrimPrefix(p.Text, "Attachment: "), "\n")
			var name string
			if json.Unmarshal([]byte(label), &name) == nil && name != "" {
				if hasBody {
					media := mediaTypes[strings.ToLower(filepath.Ext(name))]
					attachments = append(attachments, attachment{name, media, []byte(body)})
					continue
				}
				if i+1 < len(items) && items[i+1].Type == "input_image" {
					continue
				}
			}
		}
		switch {
		case p.Text != "":
			lines = append(lines, p.Text)
		case p.Refusal != "":
			lines = append(lines, p.Refusal)
		case p.Type == "input_image" || p.Type == "image":
			if !files {
				lines = append(lines, "[image]")
				continue
			}
			a := attachment{Name: "Image"}
			if i > 0 {
				if name, ok := strings.CutPrefix(items[i-1].Text, "Attachment: "); ok {
					_ = json.Unmarshal([]byte(name), &a.Name)
				}
			}
			media, b64, ok := strings.Cut(p.URL, ";base64,")
			if ok && (media == "data:image/png" || media == "data:image/jpeg") && len(b64) <= base64.StdEncoding.EncodedLen(2<<20) {
				if data, err := base64.StdEncoding.DecodeString(b64); err == nil {
					a.MediaType = strings.TrimPrefix(media, "data:")
					a.Data = data
					if filepath.Ext(a.Name) == "" {
						a.Name += "." + strings.TrimPrefix(a.MediaType, "image/")
					}
				}
			}
			attachments = append(attachments, a)
		}
	}
	return strings.Join(lines, "\n"), attachments
}

func pretty(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	text := content(raw)
	if raw[0] == '"' {
		raw = []byte(text)
	} else if text != "" {
		return text
	}
	var out bytes.Buffer
	if json.Indent(&out, raw, "", "  ") == nil {
		return out.String()
	}
	return string(raw)
}

// Adjust the suffix boundary for results that finish a call in the retained
// prefix. The ID of a provider call can be reused, unlike the entry identity.
func (w *Window) project(v *client.View) []*message {
	old := w.view.Peek()
	rows := w.rows.Peek()
	if w.stream != nil && len(rows) > 0 && rows[len(rows)-1] == w.stream.row {
		rows = rows[:len(rows)-1]
	}
	cut := v.ReplaceFrom
	if cut == 0 {
		w.byCall = make(map[string]*message)
	} else {
		include := func(entries []client.Entry) {
			for _, e := range entries[v.ReplaceFrom:] {
				if row := w.byCall[e.CallEntryID]; row != nil {
					cut = min(cut, row.offset)
				}
			}
		}
		if old != nil && v.ReplaceFrom <= len(old.Entries) {
			include(old.Entries)
		}
		include(v.Entries)
		if cut < len(v.Entries) && len(rows) > 0 && rows[len(rows)-1].role == "tools" {
			cut = min(cut, rows[len(rows)-1].offset)
		}
	}
	n := len(rows)
	for n > 0 && rows[n-1].offset >= cut {
		n--
		for _, call := range rows[n].tools {
			delete(w.byCall, call.id)
		}
	}
	rows = slices.Clip(rows[:n])
	for i := cut; i < len(v.Entries); i++ {
		e := v.Entries[i]
		item := &e.Item
		key := e.ID
		if key == "" {
			key = fmt.Sprintf("entry:%d", i)
		}
		row := &message{key: key, offset: i, role: item.Role, execution: e.ExecutionID, streamID: e.StreamID, narration: e.Narration}
		switch item.Type {
		case "message":
			if item.Role != "user" && item.Role != "assistant" {
				continue
			}
			raw := item.Content
			if len(raw) == 0 {
				raw = item.Parts
			}
			text, files := parts(raw, item.Role == "user")
			if text == "" && len(files) == 0 {
				continue
			}
			if item.Role == "user" && internalPrompt(text) {
				continue
			}
			if e.StreamID != "" {
				row.key = "stream/" + e.StreamID
			}
			row.text, row.done = ui.NewSignal(text), ui.NewSignal(true)
			row.files = files
		case "reasoning":
			text := content(item.Summary)
			if text == "" {
				text = content(item.Content)
			}
			if text == "" {
				text = item.Text
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			row.role = "reasoning"
			row.text, row.done = ui.NewSignal(text), ui.NewSignal(true)
		case "function_call", "custom_tool_call":
			args := item.Arguments
			if len(args) == 0 {
				args = item.Input
			}
			call := &toolCall{id: e.ID, invocation: e.InvocationID, name: item.Name, args: pretty(args)}
			row.role = "tools"
			if len(rows) > 0 && rows[len(rows)-1].role == "tools" && rows[len(rows)-1].execution == e.ExecutionID && rows[len(rows)-1].offset >= cut {
				group := rows[len(rows)-1]
				group.tools = append(group.tools, call)
				w.byCall[e.ID] = group
				continue
			}
			row.tools = []*toolCall{call}
			w.byCall[e.ID] = row
		case "function_call_output", "custom_tool_call_output":
			if group := w.byCall[e.CallEntryID]; group != nil {
				for _, call := range group.tools {
					if call.id != e.CallEntryID {
						continue
					}
					call.output, call.outcome = pretty(item.Output), e.Outcome.Kind
					if call.outcome == "" {
						switch {
						case item.IsError:
							call.outcome = "failure"
						case item.Status == "skipped":
							call.outcome = "skipped"
						default:
							call.outcome = "completed"
						}
					}
					if e.Outcome.ExitCode != nil {
						call.outcome += fmt.Sprintf(" · exit %d", *e.Outcome.ExitCode)
					}
					break
				}
			}
			continue
		default:
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

func internalPrompt(text string) bool {
	s := strings.TrimSpace(text)
	return strings.HasPrefix(s, "[Lune runtime context]\n") || s == "Commands are still running. Use command_status until they finish, or explicitly command_stop them before submitting a final answer. A command start receipt is not evidence of success."
}
