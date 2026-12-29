package commands

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestCommandUTF8Pages(t *testing.T) {
	for _, char := range []string{"中", "🌙", "é"} {
		for split := 1; split < len(char); split++ {
			x := strings.Repeat("a", ReadLimit-split) + char
			r := Record{Output: []byte(x), End: int64(len(x)), Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{Status: tool.CommandSucceeded}}}
			a, err := output(r, tool.CommandReadOptions{Cursor: 0})
			if err != nil || a.NextCursor != int64(len(x)-len(char)) {
				t.Fatal(a.NextCursor, err)
			}
			b, err := output(r, tool.CommandReadOptions{Cursor: a.NextCursor})
			if err != nil || a.Output+b.Output != x || b.NextCursor != r.End {
				t.Fatalf("lost %q split at %d: %v", char, split, err)
			}
			j := job{record: Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{Status: tool.CommandRunning}}}, changed: make(chan struct{})}
			appendOutput(&j, []byte(char[:split]))
			page, err := output(j.record, tool.CommandReadOptions{Cursor: 0})
			if err != nil || page.Output != "" || page.NextCursor != 0 {
				t.Fatal(page, err)
			}
			appendOutput(&j, []byte(char[split:]))
			page, err = output(j.record, tool.CommandReadOptions{Cursor: page.NextCursor})
			if err != nil || page.Output != char || page.NextCursor != int64(len(char)) {
				t.Fatal(page, err)
			}
		}
	}
}

func TestCommandModelOutputBudget(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	exit := 1
	raw := tool.CommandOutput{Command: tool.CommandInfo{SessionID: "private-owner", Command: "long command", Status: tool.CommandFailed, ExitCode: &exit},
		Output: strings.Repeat("<tag>", 10000), Error: "failed", NetworkDisabled: true}
	{
		obs := raw.Observation(t.Context(), tool.OutputLimit{}, false)
		reply, cut, orig := []byte(obs.Output), obs.Details.Truncated, obs.Details.OriginalBytes
		var page tool.CommandOutput
		if !cut || orig != len(raw.Output)+len(raw.Error) || len(reply) > tool.OutputMaxBytes || !utf8.Valid(reply) || json.Unmarshal(reply, &page) != nil {
			t.Fatalf("bytes=%d truncated=%v", len(reply), cut)
		}
		if !strings.Contains(page.Output, "<tag>") || !strings.Contains(page.Output, "Full output:") || page.Error != "failed" || !page.NetworkDisabled || page.Command.ExitCode == nil || *page.Command.ExitCode != exit {
			t.Fatalf("lost output or error (%d bytes)", len(page.Output))
		}
		for _, field := range []string{"session_id", "command_text", "started_at", "invocation_id", "next_cursor", "private-owner", "job"} {
			if bytes.Contains(reply, []byte(field)) {
				t.Errorf("redundant %s in finished command", field)
			}
		}
	}
	raw.Output = "text"
	raw.Command.ID = "job"
	raw.Command.Status = tool.CommandRunning
	raw.Command.Background = true
	raw.NextCursor = 4
	raw.EndCursor = 20
	obs := raw.Observation(t.Context(), tool.OutputLimit{}, false)
	data, cut := []byte(obs.Output), obs.Details.Truncated
	var page tool.CommandOutput
	if cut || json.Unmarshal(data, &page) != nil || page.Command.ID != "job" || !page.Command.Background || page.NextCursor != 4 || page.EndCursor != 20 || page.Output != "text" {
		t.Fatal("lost command controls")
	}
}

func TestEscapedCommandLinePreservesRequestedEnd(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	line := "开头" + strings.Repeat("a", 20000) + strings.Repeat("<", 8000) + "结尾"
	obs := (tool.CommandOutput{Output: line}).Observation(t.Context(), tool.OutputLimit{}, false)
	var page tool.CommandOutput
	if !obs.Details.Truncated || len(obs.Output) > 8192 || json.Unmarshal([]byte(obs.Output), &page) != nil {
		t.Fatal("invalid command output")
	}
	for _, want := range []string{"开头", "结尾", "Full output:"} {
		if !strings.Contains(page.Output, want) || strings.Contains(page.Output, "�") {
			t.Errorf("missing %s, retained %d bytes", want, len(page.Output))
		}
	}
}

func TestResumableCommandBudget(t *testing.T) {
	raw := bytes.Repeat([]byte("行<&>\xff\n"), 500)
	r := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "job", Status: tool.CommandSucceeded}}, Output: raw, End: int64(len(raw))}
	for _, lines := range []int{0, 3} {
		var got strings.Builder
		for cursor := int64(0); cursor < r.End; {
			out, err := output(r, tool.CommandReadOptions{Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			data := []byte(out.Observation(t.Context(), tool.OutputLimit{MaxBytes: 512, MaxLines: lines}, true).Output)
			var p tool.CommandOutput
			if len(data) > 512 || json.Unmarshal(data, &p) != nil || p.NextCursor <= cursor || p.NextCursor < r.End && !p.Clipped || p.Truncated {
				t.Fatalf("invalid page %s", data)
			}
			got.WriteString(p.Output)
			cursor = p.NextCursor
		}
		if got.String() != string([]rune(string(raw))) {
			t.Fatal("output lost or repeated")
		}
	}
}

func TestCommandPreviewUsesRawCursors(t *testing.T) {
	for _, unit := range []string{"a", "行<&>\n", "🌙\x00\"\n\xFF", "a\u2028&\u2029"} {
		for _, size := range []int{8100, 11000, 2 * ReadLimit, OutputLimit + 104} {
			raw := []byte("HEAD\n" + strings.Repeat(unit, size/len(unit)) + "\nFINAL")
			j := job{record: Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "job", Status: tool.CommandFailed, ExitCode: new(7)}}, Error: "failure"}, changed: make(chan struct{})}
			j.record.Request.Sandbox.PermissionMode = "workspace"
			appendOutput(&j, raw)
			out, err := output(j.record, tool.CommandReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			obs := out.Observation(t.Context(), tool.OutputLimit{}, false)
			reply, cut, orig := []byte(obs.Output), obs.Details.Truncated, obs.Details.OriginalBytes
			var p struct {
				tool.CommandOutput
				Tail int64 `json:"tail_cursor"`
			}
			if len(reply) > 8192 || !utf8.Valid(reply) || json.Unmarshal(reply, &p) != nil ||
				p.Command.Status != tool.CommandFailed || p.Command.ExitCode == nil || *p.Command.ExitCode != 7 || !p.NetworkDisabled || p.Error != "failure" {
				t.Fatalf("invalid page for %q, size=%d reply=%d", unit, size, len(reply))
			}
			if !strings.HasPrefix(p.Output, "HEAD\n") || !strings.HasSuffix(p.Output, "\nFINAL") {
				t.Fatalf("missing evidence for %q, size=%d", unit, size)
			}
			if text, clipped := out.PreviewText(); text != p.Output || clipped != cut || obs.Details.Output != text {
				t.Fatalf("diagnosis diverged for %q, size=%d", unit, size)
			}
			if !cut {
				if p.Output != string(raw) || p.Command.ID != "" || p.Clipped {
					t.Fatal("short log changed")
				}
				continue
			}
			if !p.Clipped || p.Command.ID != "job" || p.EndCursor != int64(len(raw)) || p.NextCursor <= 0 || p.Tail <= p.NextCursor || p.Tail >= p.EndCursor ||
				orig != len(raw)+len(out.Error) || p.Truncated != (len(raw) > OutputLimit) || (p.Gap != nil) != p.Truncated {
				t.Fatalf("incorrect positions %d %d %d of %d, cut=%v orig=%d", p.NextCursor, p.Tail, p.EndCursor, len(raw), cut, orig)
			}
			if p.Output != string([]rune(string(raw[:p.NextCursor])))+"\n[... omitted ...]\n"+string([]rune(string(raw[p.Tail:]))) {
				t.Fatalf("cursor drift at %d and %d for %q", p.NextCursor, p.Tail, unit)
			}
			page, err := output(j.record, tool.CommandReadOptions{Cursor: p.NextCursor, LimitBytes: 64})
			if err != nil || page.Cursor != p.NextCursor || page.NextCursor <= page.Cursor || page.NextCursor > page.Cursor+64 ||
				page.Output != string([]rune(string(raw[page.Cursor:page.NextCursor]))) {
				t.Fatalf("cannot continue omitted range at %d: %v", p.NextCursor, err)
			}
		}
	}
}

func TestCommandTailAndPreviewModes(t *testing.T) {
	text := "first\n" + strings.Repeat("甲", ReadLimit) + "\nlast"
	rec := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "id", Status: tool.CommandRunning}}, Output: []byte(text), End: int64(len(text))}
	for _, status := range []tool.CommandStatus{tool.CommandRunning, tool.CommandSucceeded} {
		rec.Info.Status = status
		out, err := output(rec, tool.CommandReadOptions{Tail: true})
		if err != nil || out.Cursor < rec.End-ReadLimit || out.Output != text[out.Cursor:] || out.NextCursor != rec.End || !strings.HasSuffix(out.Output, "last") {
			t.Fatalf("tail cursor=%d next=%d err=%v", out.Cursor, out.NextCursor, err)
		}
		first, _ := output(rec, tool.CommandReadOptions{})
		m := []byte(first.Observation(t.Context(), tool.OutputLimit{}, false).Output)
		var page tool.CommandOutput
		if json.Unmarshal(m, &page) != nil || !strings.HasPrefix(page.Output, "first") {
			t.Fatal("invalid initial observation")
		}
		if status.Active() && (page.Output != text[:page.NextCursor] || bytes.Contains(m, []byte("tail_cursor"))) {
			t.Fatal("running cursor skipped output")
		}
	}
	screen := tool.CommandOutput{Command: rec.Info.CommandInfo, Screen: &tool.TerminalScreen{Revision: 17}, Output: strings.Repeat("界", 8000)}
	obs := screen.Observation(t.Context(), tool.OutputLimit{}, false)
	m, cut := []byte(obs.Output), obs.Details.Truncated
	var page tool.CommandOutput
	if cut || json.Unmarshal(m, &page) != nil || page.Output != screen.Output || page.Screen == nil || page.Screen.Revision != 17 {
		t.Fatal("terminal screen turned into a log preview")
	}
}

func TestPreviewHonorsEnvelopeAndLineLimits(t *testing.T) {
	text := strings.Repeat("line\n", 3000) + "final"
	rec := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "job", Status: tool.CommandSucceeded}}, Output: []byte(text), End: int64(len(text)), Error: strings.Repeat("<error>", 2000)}
	out, _ := output(rec, tool.CommandReadOptions{})
	for _, n := range []int{1, 3, 40, 128, 512, 8192, 9000} {
		obs := out.Observation(t.Context(), tool.OutputLimit{MaxBytes: n, MaxLines: 3}, false)
		reply, cut := []byte(obs.Output), obs.Details.Truncated
		if !cut || len(reply) > min(n, 8192) || !json.Valid(reply) {
			t.Fatalf("invalid %d byte budget: %d", n, len(reply))
		}
		if n >= 512 {
			var p tool.CommandOutput
			if json.Unmarshal(reply, &p) != nil || !strings.HasSuffix(p.Output, "final") || strings.Count(p.Output, "line\n") != 2 || p.Error == "" {
				t.Fatalf("lost evidence at %d bytes", n)
			}
		}
	}
}

func TestSingleLinePreviewStartsRecoveryAtZero(t *testing.T) {
	text := "first\nmiddle\nlast\n"
	rec := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "job", Status: tool.CommandSucceeded}}, Output: []byte(text), End: int64(len(text))}
	out, _ := output(rec, tool.CommandReadOptions{})
	preview := out.Observation(t.Context(), tool.OutputLimit{MaxLines: 1}, false)
	var p struct {
		Next   *int64 `json:"next_cursor"`
		Tail   int64  `json:"tail_cursor"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(preview.Output), &p); err != nil || p.Next == nil || *p.Next != 0 || p.Tail != 13 || !strings.HasSuffix(p.Output, "last\n") || strings.Contains(p.Output, "middle") {
		t.Fatal(preview.Output, err)
	}
	read := out.Observation(t.Context(), tool.OutputLimit{}, true)
	if err := json.Unmarshal([]byte(read.Output), &p); err != nil || p.Next == nil || *p.Next != int64(len(text)) || p.Output != text {
		t.Fatal(read.Output, err)
	}
}
