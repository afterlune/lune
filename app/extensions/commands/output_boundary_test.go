package commands

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestCommandUTF8Pages(t *testing.T) {
	for _, char := range []string{"中", "🌙", "é"} {
		for split := 1; split < len(char); split++ {
			x := strings.Repeat("a", ReadLimit-split) + char
			r := Record{Output: []byte(x), End: int64(len(x)), Info: tool.CommandInfo{Status: tool.CommandSucceeded}}
			a, err := output(r, 0)
			if err != nil || a.NextCursor != int64(len(x)-len(char)) {
				t.Fatal(a.NextCursor, err)
			}
			b, err := output(r, a.NextCursor)
			if err != nil || a.Output+b.Output != x || b.NextCursor != r.End {
				t.Fatalf("lost %q split at %d: %v", char, split, err)
			}
			j := job{record: Record{Info: tool.CommandInfo{Status: tool.CommandRunning}}, changed: make(chan struct{})}
			appendOutput(&j, []byte(char[:split]))
			page, err := output(j.record, 0)
			if err != nil || page.Output != "" || page.NextCursor != 0 {
				t.Fatal(page, err)
			}
			appendOutput(&j, []byte(char[split:]))
			page, err = output(j.record, page.NextCursor)
			if err != nil || page.Output != char || page.NextCursor != int64(len(char)) {
				t.Fatal(page, err)
			}
		}
	}
}

func TestCommandModelOutputBudget(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	exit := 1
	raw := tool.CommandOutput{Command: tool.CommandInfo{ID: "job", SessionID: "private-owner", Command: "long command", Status: tool.CommandFailed, ExitCode: &exit},
		Output: strings.Repeat("<tag>", 10000), Error: "failed", NetworkDisabled: true}
	for _, tail := range []bool{false, true} {
		reply, cut, orig := tool.BudgetManagedCommandOutput(t.Context(), raw, tool.OutputLimit{}, tail)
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
	raw.Command.Status = tool.CommandRunning
	raw.Command.Background = true
	raw.NextCursor = 4
	raw.EndCursor = 20
	data, cut, _ := tool.BudgetManagedCommandOutput(t.Context(), raw, tool.OutputLimit{}, false)
	var page tool.CommandOutput
	if cut || json.Unmarshal(data, &page) != nil || page.Command.ID != "job" || !page.Command.Background || page.NextCursor != 4 || page.EndCursor != 20 || page.Output != "text" {
		t.Fatal("lost command controls")
	}
}

func TestEscapedCommandLinePreservesRequestedEnd(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	line := "开头" + strings.Repeat("a", 20000) + strings.Repeat("<", 8000) + "结尾"
	for _, tail := range []bool{false, true} {
		reply, cut, _ := tool.BudgetManagedCommandOutput(t.Context(), tool.CommandOutput{Output: line}, tool.OutputLimit{}, tail)
		var page tool.CommandOutput
		if !cut || len(reply) > tool.OutputMaxBytes || json.Unmarshal(reply, &page) != nil {
			t.Fatal("invalid command output")
		}
		want := "开头"
		if tail {
			want = "结尾"
		}
		if !strings.Contains(page.Output, want) || !strings.Contains(page.Output, "Full output:") || strings.Contains(page.Output, "�") {
			t.Errorf("missing %s or spill link, retained %d bytes", want, len(page.Output))
		}
	}
}

func TestResumableCommandBudget(t *testing.T) {
	raw := bytes.Repeat([]byte("行<&>\xff\n"), 500)
	r := Record{Info: tool.CommandInfo{ID: "job", Status: tool.CommandSucceeded}, Output: raw, End: int64(len(raw))}
	for _, lines := range []int{0, 3} {
		var got strings.Builder
		for cursor := int64(0); cursor < r.End; {
			out, err := output(r, cursor)
			if err != nil {
				t.Fatal(err)
			}
			data, _, _ := tool.BudgetManagedCommandOutput(t.Context(), out, tool.OutputLimit{MaxBytes: 512, MaxLines: lines}, true)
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
