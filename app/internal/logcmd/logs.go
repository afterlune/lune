// Package logcmd resolves human command controls consistently across hosts.
package logcmd

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/slashcmd"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

func usageError() error {
	cmd, _ := slashcmd.Find("/logs")
	return errors.New(cmd.Usage)
}

type View struct {
	ID, Text, Note string
	Command        tool.CommandInfo
}

// Target preserves an explicit zero cursor. Without a cursor the viewer follows the tail.
type Target struct {
	ID        string `json:"id"`
	Cursor    *int64 `json:"cursor,omitempty"`
	TailLines int    `json:"tailLines,omitempty"`
}

func resolve(target string, commands []tool.CommandInfo) (tool.CommandInfo, error) {
	if len(strings.Fields(target)) != 1 || strings.TrimSpace(target) != target {
		return tool.CommandInfo{}, errors.New("expected a command ID or unique prefix")
	}
	var match tool.CommandInfo
	prefix := strings.ToLower(target)
	for _, cmd := range commands {
		if strings.HasPrefix(strings.ToLower(cmd.ID), prefix) {
			if match.ID != "" {
				return tool.CommandInfo{}, fmt.Errorf("process ID prefix %q is ambiguous. Use a longer prefix.", target)
			}
			match = cmd
		}
	}
	if match.ID == "" {
		return match, fmt.Errorf("Process %q not found.", target)
	}
	return match, nil
}

func Resolve(args []string, commands []tool.CommandInfo) (Target, error) {
	var t Target
	if len(args) == 3 {
		switch args[1] {
		case "--tail", "-n":
			n, err := strconv.Atoi(args[2])
			if err != nil || n <= 0 {
				return t, usageError()
			}
			t.TailLines = n
		case "--cursor":
			n, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil || n < 0 {
				return t, usageError()
			}
			t.Cursor = &n
		default:
			return t, usageError()
		}
	} else if len(args) != 1 {
		return t, usageError()
	}
	match, err := resolve(args[0], commands)
	t.ID = match.ID
	return t, err
}

// DisplayIDs uses the full ID for every collision, so a label copied
// from the same command list is always a valid command target.
func DisplayIDs(commands []tool.CommandInfo) map[string]string {
	counts := make(map[string]int, len(commands))
	labels := make(map[string]string, len(commands))
	for _, cmd := range commands {
		short := cmd.ID[:min(8, len(cmd.ID))]
		counts[strings.ToLower(short)]++
		labels[cmd.ID] = short
	}
	for id, short := range labels {
		if counts[strings.ToLower(short)] > 1 {
			labels[id] = id
		}
	}
	return labels
}

func Read(args []string, commands []tool.CommandInfo, read func(string, tool.CommandReadOptions) (tool.CommandOutput, error)) (View, error) {
	target, err := Resolve(args, commands)
	if err != nil {
		return View{}, err
	}
	id := target.ID
	opts := tool.CommandReadOptions{Tail: true, TailLines: target.TailLines}
	if target.Cursor != nil {
		opts = tool.CommandReadOptions{Cursor: *target.Cursor}
	} else if opts.TailLines == 0 {
		opts.TailLines = 50
	}
	out, err := read(id, opts)
	if err != nil {
		return View{}, err
	}
	short := DisplayIDs(commands)[id]
	v := View{Command: out.Command, ID: short, Text: terminaltext.Sanitize(out.Output)}
	var notes []string
	if out.Gap != nil {
		notes = append(notes, fmt.Sprintf("Bytes [%d, %d) no longer retained.", out.Gap.From, out.Gap.To))
	}
	if out.Truncated && out.Gap == nil {
		notes = append(notes, "Captured output is incomplete.")
	}
	if opts.Tail && out.Screen == nil {
		if out.Cursor > 0 {
			notes = append(notes, fmt.Sprintf("From start: /logs %s --cursor 0", v.ID))
		}
	} else if out.Screen == nil {
		notes = append(notes, fmt.Sprintf("Bytes [%d, %d) of %d.", out.Cursor, out.NextCursor, out.EndCursor))
		if out.NextCursor > out.Cursor && out.NextCursor < out.EndCursor {
			notes = append(notes, fmt.Sprintf("Next: /logs %s --cursor %d", v.ID, out.NextCursor))
		}
	}
	if out.Error != "" {
		notes = append(notes, terminaltext.Sanitize(out.Error))
	}
	v.Note = strings.Join(notes, "\n")
	return v, nil
}
