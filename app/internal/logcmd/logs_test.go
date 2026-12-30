package logcmd

import (
	"errors"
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

func TestCommandTargetsAndBatchStop(t *testing.T) {
	list := []tool.CommandInfo{{ID: "abcd1", Status: tool.CommandRunning}, {ID: "abcd2", Status: tool.CommandSucceeded}, {ID: "other", Status: tool.CommandStopping}}
	calls := 0
	stop := func(id string) (tool.CommandOutput, error) {
		calls++
		if id == "other" {
			return tool.CommandOutput{}, errors.New("unavailable")
		}
		return tool.CommandOutput{Command: tool.CommandInfo{ID: id, Status: tool.CommandCancelled}}, nil
	}
	for _, target := range []string{"", "abcd", "abcd2", "missing", "all extra"} {
		if _, err := Stop(target, list, stop); err == nil || calls != 0 {
			t.Fatal("invalid target dispatched", target)
		}
	}
	target, err := Resolve([]string{"ABCD1", "--cursor", "0"}, list)
	if err != nil || target.Cursor == nil || *target.Cursor != 0 || target.ID != "abcd1" {
		t.Fatal(target, err)
	}
	result, err := Stop("all", list, stop)
	if err != nil || calls != 2 || len(result.Stopped) != 1 || result.Stopped[0] != "abcd1" || len(result.Failures) != 1 {
		t.Fatal(result, err)
	}
}

func TestCollisionLabelsResolveToUniqueCommands(t *testing.T) {
	commands := []tool.CommandInfo{{ID: "12345678aaa"}, {ID: "12345678bbb"}, {ID: "othercommand"}}
	labels := DisplayIDs(commands)
	for _, cmd := range commands {
		target, err := Resolve([]string{labels[cmd.ID]}, commands)
		if err != nil || target.ID != cmd.ID {
			t.Fatal("ambiguous label", err)
		}
	}
	if labels["othercommand"] != "othercom" {
		t.Fatal("not shortened")
	}
}
