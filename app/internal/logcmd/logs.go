// Package logcmd shares the /logs command and cursor hints between terminal hosts.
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

func Read(args []string, commands []tool.CommandInfo, read func(string, tool.CommandReadOptions) (tool.CommandOutput, error)) (View, error) {
	opts := tool.CommandReadOptions{Tail: true}
	lines := 50
	if len(args) == 3 {
		switch args[1] {
		case "--tail", "-n":
			n, err := strconv.Atoi(args[2])
			if err != nil || n <= 0 {
				return View{}, usageError()
			}
			lines = n
		case "--cursor":
			cursor, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil || cursor < 0 {
				return View{}, usageError()
			}
			opts = tool.CommandReadOptions{Cursor: cursor}
		default:
			return View{}, usageError()
		}
	} else if len(args) != 1 {
		return View{}, usageError()
	}
	target := strings.ToLower(args[0])
	var id string
	for _, cmd := range commands {
		if strings.HasPrefix(strings.ToLower(cmd.ID), target) {
			if id != "" {
				return View{}, fmt.Errorf("Process ID prefix %q is ambiguous. Use a longer prefix.", target)
			}
			id = cmd.ID
		}
	}
	if id == "" {
		return View{}, fmt.Errorf("Process %q not found.", target)
	}
	out, err := read(id, opts)
	if err != nil {
		return View{}, err
	}
	short := id[:min(8, len(id))]
	for _, cmd := range commands {
		if cmd.ID != id && strings.HasPrefix(cmd.ID, short) {
			short = id
			break
		}
	}
	v := View{Command: out.Command, ID: short, Text: terminaltext.Sanitize(out.Output)}
	var notes []string
	if out.Gap != nil {
		notes = append(notes, fmt.Sprintf("Bytes [%d, %d) no longer retained.", out.Gap.From, out.Gap.To))
	}
	if opts.Tail && out.Screen == nil {
		parts := tool.SplitOutputLines(v.Text)
		if len(parts) > lines {
			v.Text = strings.Join(parts[len(parts)-lines:], "")
		}
		if out.Cursor > 0 || len(parts) > lines {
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
