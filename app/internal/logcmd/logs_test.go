package logcmd

import (
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/tool"
)

func TestLogsReadTailOrExplicitPage(t *testing.T) {
	commands := []tool.CommandInfo{{ID: "a1", Status: tool.CommandSucceeded}, {ID: "ab", Status: tool.CommandFailed}}
	var calls int
	read := func(id string, opt tool.CommandReadOptions) (tool.CommandOutput, error) {
		calls++
		if id != "a1" {
			t.Fatal(id)
		}
		if opt.Tail && opt.TailLines == 2 {
			return tool.CommandOutput{Output: "\x1b]52;\aend\r!\n  last\n", Cursor: 99000, NextCursor: 99024, EndCursor: 99024}, nil
		}
		if opt.Cursor != 6 {
			t.Fatal(opt)
		}
		return tool.CommandOutput{Output: "part", Cursor: 10, NextCursor: 14, EndCursor: 20, Gap: &tool.CommandRange{From: 5, To: 10}}, nil
	}
	v, err := Read([]string{"a1", "--tail", "2"}, commands, read)
	if err != nil || v.Text != "]52;end!\n  last\n" || !strings.Contains(v.Note, "--cursor 0") {
		t.Fatal(v, err)
	}
	v, err = Read([]string{"a1", "--cursor", "6"}, commands, read)
	if err != nil || v.Text != "part" || !strings.Contains(v.Note, "[5, 10)") || !strings.Contains(v.Note, "[10, 14)") || !strings.Contains(v.Note, "--cursor 14") {
		t.Fatal(v, err)
	}
	for _, args := range [][]string{{"a"}, {"no"}, {"a1", "--tail", "0"}, {"a1", "-n", "bad"}, {"a1", "--cursor", "-1"}, {"a1", "--cursor", "0", "--tail", "1"}} {
		if _, err = Read(args, commands, read); err == nil {
			t.Fatal(args)
		}
	}
	if calls != 2 {
		t.Fatal("invalid request reached runtime")
	}
}
