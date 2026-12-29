package tool

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/commandlog"
)

// The call already carries the command text. Only include an identifier
// when the model can use it to control the process or read another page.
type commandPage struct {
	Search     *CommandSearch  `json:"search,omitempty"`
	Gap        *CommandRange   `json:"gap,omitempty"`
	TailCursor int64           `json:"tail_cursor,omitempty"`
	Screen     *TerminalScreen `json:"screen,omitempty"`
	Command    struct {
		ID         string        `json:"id,omitempty"`
		Status     CommandStatus `json:"status"`
		Background bool          `json:"background,omitempty"`
		ExitCode   *int          `json:"exit_code,omitempty"`
	} `json:"command"`
	Output          string `json:"output"`
	Error           string `json:"error,omitempty"`
	NetworkDisabled bool   `json:"network_disabled,omitempty"`
	Clipped         bool   `json:"clipped,omitempty"`
	Truncated       bool   `json:"truncated,omitempty"`
	Cursor          int64  `json:"cursor,omitempty"`
	NextCursor      *int64 `json:"next_cursor,omitempty"`
	EndCursor       int64  `json:"end_cursor,omitempty"`
}

// Observation builds transient display text and the durable model result from
// one snapshot. An explicit cursor always requests a contiguous process page.
func (out CommandOutput) Observation(ctx context.Context, limit OutputLimit, explicit bool) Result {
	maxBytes := commandlog.PreviewLimit
	if out.Screen != nil {
		limit.MaxLines = 0
	}
	if out.Screen != nil || out.Command.Status.Active() && out.Search == nil {
		maxBytes = OutputMaxBytes
	}
	if limit.MaxBytes <= 0 || limit.MaxBytes > maxBytes {
		limit.MaxBytes = maxBytes
	}
	page := out.page(ctx, limit, explicit)
	data, _ := json.Marshal(page)
	if len(data) > limit.MaxBytes {
		// The fixed fields alone exceed a caller's custom limit.
		data = []byte(`{"error":"command metadata exceeds output budget"}`)
		if len(data) > limit.MaxBytes {
			data = []byte(`{}`)
		}
		if limit.MaxBytes == 1 {
			data = []byte("0")
		}
		page.Clipped = true
	}
	details := &ExecutionDetails{Output: page.Output, Command: &out, Truncated: page.Clipped}
	if page.Clipped {
		n := len(out.Output)
		if out.Command.ID != "" && out.EndCursor > 0 {
			n = int(out.EndCursor)
			if explicit || out.Search != nil || out.Command.Status.Active() {
				n = int(out.NextCursor - out.Cursor)
			}
		}
		details.OriginalBytes = n + len(out.Error)
		NotifyOutputTruncated(ctx, details.OriginalBytes)
	}
	return Result{Output: string(data), Details: details}
}

// PreviewText selects the same evidence for diagnosis without publishing
// command controls or creating a spill file in the diagnostic session.
func (out CommandOutput) PreviewText() (string, bool) {
	page := out.page(nil, OutputLimit{MaxBytes: commandlog.PreviewLimit}, false)
	return page.Output, page.Clipped || page.Truncated || out.NextCursor < out.EndCursor
}

func (out CommandOutput) page(ctx context.Context, limit OutputLimit, explicit bool) commandPage {
	info := out.Command
	page := commandPage{Search: out.Search, Screen: out.Screen, NetworkDisabled: out.NetworkDisabled, Truncated: out.Truncated, Gap: out.Gap, Clipped: out.Clipped}
	page.Command.Status, page.Command.ExitCode, page.Command.Background = info.Status, info.ExitCode, info.Background
	continuous := explicit || out.Search != nil || info.Status.Active() || out.Screen != nil || out.Cursor > 0
	if continuous || info.Background || out.Truncated || out.NextCursor < out.EndCursor {
		page.Command.ID = info.ID
		if out.Screen == nil && info.ID != "" {
			page.Cursor, page.NextCursor, page.EndCursor = out.Cursor, new(out.NextCursor), out.EndCursor
		}
	}

	// Account for the encoded envelope and JSON escaping before splitting
	// the text. A large error alone must not force a cut in a short log.
	page.Error = out.Error
	body := out.Output
	var lines []string
	if limit.MaxLines > 0 {
		lines = SplitOutputLines(body)
	}
	whole := (continuous || len(out.PreviewTail) == 0) && (limit.MaxLines <= 0 || len(lines) <= limit.MaxLines) && len(body) <= limit.MaxBytes
	fits := func() bool {
		if !whole || len(page.Error) > limit.MaxBytes {
			return false
		}
		page.Output = body
		data, _ := json.Marshal(page)
		if len(data) <= limit.MaxBytes {
			return true
		}
		page.Output = ""
		return false
	}
	if fits() {
		return page
	}
	page.Clipped = true
	page.Error = fitCommandText(out.Error, limit.MaxBytes/4, false)
	if page.Error != out.Error && fits() {
		return page
	}
	if continuous {
		// Reserve the widest possible starting cursor before trimming context.
		if out.Search != nil && out.Search.Match != nil {
			page.Cursor = out.Search.Match.From
		}
		envelope, _ := json.Marshal(page)
		room := limit.MaxBytes - len(envelope)
		if out.Screen != nil && ctx != nil && room > 0 {
			page.Output, _ = budgetOutputWithin(ctx, body, OutputLimit{MaxBytes: room, MaxLines: limit.MaxLines}, false, false, jsonTextBytes)
			return page
		}
		start := 0
		if out.Search != nil && out.Search.Match != nil {
			start = out.matchWindowStart(room, limit.MaxLines)
			page.Cursor = out.Cursor + sourceLength(out.SourceBytes, body[:start])
			body = body[start:]
			if limit.MaxLines > 0 {
				lines = SplitOutputLines(body)
			}
		}
		if limit.MaxLines > 0 && len(lines) > limit.MaxLines {
			body = strings.Join(lines[:limit.MaxLines], "")
		}
		page.Output = fitCommandText(body, room, false)
		page.NextCursor = new(out.Cursor + sourceLength(out.SourceBytes, out.Output[:start+len(page.Output)]))
		return page
	}

	// Reserve the largest possible cursor widths before cutting either end.
	marker := "\n[... omitted ...]\n"
	if info.ID != "" {
		page.Command.ID = info.ID
		page.NextCursor, page.TailCursor, page.EndCursor = new(out.EndCursor), out.EndCursor, out.EndCursor
	} else if ctx != nil {
		label := "Full output"
		if out.Truncated {
			label = "Retained output"
		}
		if path := SpillToolOutput(ctx, body, InvocationID(ctx)); path != "" {
			marker = "\n[... omitted ... " + label + ": " + path + "]\n"
		}
	}
	base, _ := json.Marshal(page)
	room := limit.MaxBytes - len(base)
	if jsonTextBytes(marker) > room {
		marker = ""
	}
	room -= jsonTextBytes(marker)
	tail, raw := body, out.SourceBytes
	if len(out.PreviewTail) > 0 {
		raw = out.PreviewTail
		tail = string([]rune(string(raw)))
	}
	front, back := body, tail
	if limit.MaxLines > 0 {
		last := SplitOutputLines(tail)
		n := limit.MaxLines / 2
		front = strings.Join(lines[:min(n, len(lines))], "")
		back = strings.Join(last[max(0, len(last)-(limit.MaxLines-n)):], "")
	}
	front = fitCommandText(front, room/2, false)
	back = fitCommandText(back, room-jsonTextBytes(front), true)
	page.Output = front + marker + back
	if info.ID != "" {
		page.NextCursor = new(sourceLength(out.SourceBytes, front))
		page.TailCursor = out.EndCursor - sourceLength(raw, tail) + sourceLength(raw, tail[:len(tail)-len(back)])
	}
	return page
}

// Shift the start of a clipped search window so the match itself survives
// both line and wire budgets. The literal is valid UTF-8, the prefix may not be.
func (out CommandOutput) matchWindowStart(room, maxLines int) int {
	hit := out.Search.Match
	at := int(hit.From - out.Cursor)
	if out.SourceBytes != nil {
		at = len(string([]rune(string(out.SourceBytes[:at]))))
	}
	end := at + int(hit.To-hit.From)
	prefix := out.Output[:at]
	if maxLines > 0 && len(SplitOutputLines(out.Output[:end])) > maxLines {
		prefix = prefix[strings.LastIndexByte(prefix, '\n')+1:]
	}
	remaining := room - jsonTextBytes(out.Output[at:end])
	if jsonTextBytes(prefix) > remaining {
		prefix = fitCommandText(prefix, remaining/2, true)
	}
	return at - len(prefix)
}

// fitCommandText counts JSON escapes as transmitted, and cuts only between runes.
func fitCommandText(text string, room int, tail bool) string {
	if room <= 0 {
		return ""
	}
	if len(text) <= room && jsonTextBytes(text) <= room {
		return text
	}
	window := func(n int) string {
		if tail {
			i := len(text) - n
			for i < len(text) && !utf8.RuneStart(text[i]) {
				i++
			}
			return text[i:]
		}
		for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
			n--
		}
		return text[:n]
	}
	lo, hi := 0, min(room, len(text))
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if jsonTextBytes(window(mid)) <= room {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return window(lo)
}

// Invalid input bytes appear as U+FFFD in the observation, but offsets
// in the retained process output always count original bytes.
func sourceLength(raw []byte, text string) int64 {
	n := len(text)
	if raw == nil {
		return int64(n)
	}
	i := 0
	for i < len(raw) && n > 0 {
		r, size := utf8.DecodeRune(raw[i:])
		i += size
		n -= utf8.RuneLen(r)
	}
	return int64(i)
}

func jsonTextBytes(s string) int {
	data, _ := json.Marshal(s)
	return len(data) - 2
}
