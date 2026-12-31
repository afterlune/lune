package workbench

import (
	"github.com/afterlune/lune/desktop/internal/client"
	"github.com/egoist/mygo/ui/editor"
)

// Patch keeps the server's line coordinates. A missing range is a new
// hunk, never implied unchanged text. Mixed writes have no patch.
func patch(file client.File) (editor.FilePatch, bool) {
	p := editor.FilePatch{OldName: file.Path, NewName: file.Path}
	if file.Omitted != "" || len(file.Lines) == 0 {
		return p, false
	}
	if file.Kind == "created" {
		p.OldName = ""
	}
	if file.Kind == "deleted" {
		p.NewName = ""
	}
	var h *editor.PatchHunk
	var old, newLine int
	for _, l := range file.Lines {
		prefix := " "
		switch l.Kind {
		case "added":
			prefix = "+"
		case "removed":
			prefix = "-"
		case "context":
		default:
			return editor.FilePatch{}, false
		}
		if (prefix != "+" && l.OldLine < 1) || (prefix != "-" && l.NewLine < 1) {
			return editor.FilePatch{}, false
		}
		if h == nil || (old != 0 && prefix != "+" && l.OldLine != old+1) || (newLine != 0 && prefix != "-" && l.NewLine != newLine+1) {
			p.Hunks = append(p.Hunks, editor.PatchHunk{})
			h = &p.Hunks[len(p.Hunks)-1]
			old, newLine = 0, 0
		}
		if prefix != "+" {
			old = l.OldLine
			if h.OldLines == 0 {
				h.OldStart = old
			}
			h.OldLines++
		}
		if prefix != "-" {
			newLine = l.NewLine
			if h.NewLines == 0 {
				h.NewStart = newLine
			}
			h.NewLines++
		}
		h.Lines = append(h.Lines, prefix+l.Text)
	}
	return p, true
}
