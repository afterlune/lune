package commands

import (
	"bytes"

	"github.com/afterlune/lune/app/internal/commandlog"
	"github.com/afterlune/lune/app/internal/host/tool"
)

const MaxFindRunes = 256

// Search a single authorized snapshot. Do not join retained ranges, even
// temporarily. A match spanning a retention gap would fabricate evidence.
func findPage(r Record, opts tool.CommandReadOptions) (int64, []byte, *tool.CommandSearch) {
	needle := []byte(opts.Find)
	search := &tool.CommandSearch{}
	var page []byte
	base, tail := r.End-int64(len(r.Output)), r.Output
	if r.Info.Status.Active() {
		tail = tail[:commandlog.CompletePrefix(tail)]
	}
	start := max(opts.Cursor, base+int64(len(tail)))
	for _, part := range []struct {
		base int64
		data []byte
	}{{0, r.Head}, {base, tail}} {
		data := part.data
		for i := max(int64(0), opts.Cursor-part.base); i < int64(len(data)); {
			n := bytes.Index(data[i:], needle)
			if n < 0 {
				break
			}
			i += int64(n)
			at := part.base + i
			if search.Match != nil {
				search.Next = at
				return start, page, search
			}
			search.Match = &tool.CommandRange{From: at, To: at + int64(len(needle))}
			limit := opts.LimitBytes
			if limit == 0 {
				limit = 1024
			}
			// Keep the whole hit, using spare room on the other side at an edge.
			left := max(0, int(i)-(limit-len(needle))/2)
			right := min(len(data), left+limit)
			left = commandlog.SuffixStart(data, max(0, right-limit))
			page = data[left:right]
			if right < len(data) {
				page = page[:commandlog.CompletePrefix(page)]
			}
			start = part.base + int64(left)
			i++
		}
	}
	return start, page, search
}
