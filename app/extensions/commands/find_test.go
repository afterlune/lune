package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestFindRetainedCommand(t *testing.T) {
	// Straddle the usual page boundary. Include invalid bytes before the hit
	// so that display character positions cannot stand in for process offsets.
	head := bytes.Repeat([]byte("a"), ReadLimit-10)
	raw := append(head, []byte("\n\xff\x00\xff甲\nneedle.*\n末尾\n")...)
	raw = append(raw, bytes.Repeat([]byte("行<&>\n"), 20000)...)
	raw = append(raw, "needle.*"...)
	first, last := int64(bytes.Index(raw, []byte("needle.*"))), int64(len(raw)-8)
	m, _ := managerForTest(t, executorFunc(func(context.Context, tool.CommandRequest) (tool.CommandResult, error) {
		return tool.CommandResult{Output: string(raw), ExitCode: new(7)}, nil
	}), tool.CommandOptions{})
	ctx := identityContext()
	start, err := m.Start(ctx, tool.CommandRequest{Command: "build"}, 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		from       int64
		word       string
		want, next int64
	}{
		{0, "needle.*", first, last},
		{first + 1, "needle.*", last, 0},
		{last, "needle.*", last, 0},
		{last + 1, "needle.*", -1, 0},
		{0, "NEEDLE.*", -1, 0},
		{0, "needle.+", -1, 0},
		{0, "�", -1, 0},
		{0, "aa", 0, 1},
		{0, "甲\nneedle", first - 4, 0},
	} {
		out, err := m.ReadStatus(ctx, start.Command.ID, tool.CommandReadOptions{Cursor: tc.from, Find: tc.word})
		if err != nil || out.Search == nil || out.Search.Next != tc.next || out.Command.Status != tool.CommandFailed || out.Command.ExitCode == nil || *out.Command.ExitCode != 7 {
			t.Fatalf("%+v search=%+v err=%v", tc, out.Search, err)
		}
		if tc.want < 0 {
			if out.Search.Match != nil || out.Output != "" || out.Cursor != out.EndCursor || out.Truncated {
				t.Fatal(tc, out.Search)
			}
			continue
		}
		if hit := out.Search.Match; hit == nil || hit.From != tc.want || hit.To != tc.want+int64(len(tc.word)) || out.Cursor > hit.From || out.NextCursor < hit.To || out.NextCursor-out.Cursor > 1024 ||
			out.Output != string([]rune(string(raw[out.Cursor:out.NextCursor]))) || len(out.PreviewTail) != 0 {
			t.Fatalf("%+v hit=%v", tc, hit)
		}
	}
	for _, opts := range []tool.CommandReadOptions{
		{Find: "x", Tail: true}, {Find: "x", Wait: time.Second}, {Find: "x", AfterRevision: 1},
		{Find: "needle", LimitBytes: 4}, {Find: strings.Repeat("x", MaxFindRunes+1)}, {Find: "x", Cursor: -1}, {Find: "x", Cursor: int64(len(raw)) + 1},
	} {
		if _, err := m.ReadStatus(ctx, start.Command.ID, opts); err == nil {
			t.Fatalf("invalid search %+v accepted", opts)
		}
	}
}

func TestFindNeverJoinsMissingBytes(t *testing.T) {
	r := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "log", Status: tool.CommandSucceeded}}, Head: []byte("yesAA"), Output: []byte("BByes"), End: 100}
	for _, word := range []string{"yes", "AABB", "missing"} {
		for _, cursor := range []int64{0, 5, 50, 95} {
			out, err := output(r, tool.CommandReadOptions{Find: word, Cursor: cursor})
			if err != nil || !out.Truncated || out.Gap == nil || out.Gap.From != 5 || out.Gap.To != 95 || out.Search == nil {
				t.Fatal(out, err)
			}
			obs := out.Observation(t.Context(), tool.OutputLimit{}, false)
			var page tool.CommandOutput
			if err := json.Unmarshal([]byte(obs.Output), &page); err != nil || page.Search == nil || page.Gap == nil || !page.Truncated || page.Command.ID != "log" {
				t.Fatal(obs.Output)
			}
			switch {
			case word != "yes":
				if page.Output != "" || page.Search.Match != nil || !strings.Contains(obs.Output, `"match":null`) {
					t.Fatal(obs.Output)
				}
			case cursor == 0:
				if page.Search.Match == nil || page.Search.Match.From != 0 || page.Search.Next != 97 || page.Output != "yesAA" {
					t.Fatal(obs.Output)
				}
			default:
				if page.Search.Match == nil || page.Search.Match.From != 97 || page.Search.Next != 0 || page.Output != "BByes" {
					t.Fatal(obs.Output)
				}
			}
		}
	}
}

func TestFindPreservesHitWithinModelBudget(t *testing.T) {
	const word = "命中<&>"
	for _, fill := range []string{"\xff<&>\n", "文<&>\x00\x01", "🌙\n", "abcde\n"} {
		raw := []byte(strings.Repeat(fill, 4900) + word + strings.Repeat(fill, 4900))
		record := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "id", Status: tool.CommandFailed, ExitCode: new(7)}}, Output: raw, End: int64(len(raw)), Error: strings.Repeat("error!", 3000)}
		at := int64(bytes.Index(raw, []byte(word)))
		for _, n := range []int{0, len(word), ReadLimit} {
			out, err := output(record, tool.CommandReadOptions{Find: word, LimitBytes: n})
			if err != nil {
				t.Fatal(err)
			}
			for _, lines := range []int{0, 1, 3} {
				for _, budget := range []int{512, 8192} {
					r := out.Observation(t.Context(), tool.OutputLimit{MaxBytes: budget, MaxLines: lines}, true)
					var p tool.CommandOutput
					if len(r.Output) > budget || json.Unmarshal([]byte(r.Output), &p) != nil || p.Search == nil || p.Search.Match == nil || p.Search.Match.From != at ||
						p.Cursor > at || p.NextCursor < at+int64(len(word)) || !strings.Contains(p.Output, word) || p.Output != string([]rune(string(raw[p.Cursor:p.NextCursor]))) ||
						!utf8.ValidString(p.Output) || lines > 0 && len(tool.SplitOutputLines(p.Output)) > lines {
						t.Fatalf("find failed for %q, limit %d, lines %d, budget %d: %.290s", fill, n, lines, budget, r.Output)
					}
				}
			}
		}
	}
}

func TestFindSnapshotRespectsLiveAndTerminalBoundaries(t *testing.T) {
	r := Record{Info: storage.CommandMetadata{CommandInfo: tool.CommandInfo{ID: "id", Status: tool.CommandRunning}}, Output: []byte("job\xe7"), End: 4}
	page, err := output(r, tool.CommandReadOptions{Find: "job"})
	if err != nil || page.Output != "job" || page.NextCursor != 3 || page.EndCursor != 4 || page.Search.Match == nil {
		t.Fatal(page, err)
	}
	page, err = output(r, tool.CommandReadOptions{Find: "甲"})
	if err != nil || page.Search.Match != nil || page.NextCursor != 3 {
		t.Fatal("miss consumed an incomplete rune", page, err)
	}
	r.Output = append(r.Output, []byte("甲")[1:]...)
	r.End = int64(len(r.Output))
	page, err = output(r, tool.CommandReadOptions{Find: "甲", Cursor: page.NextCursor})
	if err != nil || page.Search.Match == nil || page.Search.Match.From != 3 {
		t.Fatal("lost the completed rune", page, err)
	}
	r.Request.Terminal = &tool.TerminalSize{Rows: 24, Cols: 80}
	if _, err = output(r, tool.CommandReadOptions{Find: "job"}); err == nil {
		t.Fatal("screen treated as a byte log")
	}
}
