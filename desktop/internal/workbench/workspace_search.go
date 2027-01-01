package workbench

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type fileMatch struct {
	name, snippet string
	line          int
}

func searchLines(ctx context.Context, c *client.Client, paths []string, query string) ([]fileMatch, bool) {
	query = strings.ToLower(query)
	var matches []fileMatch
	total := 0
	for _, p := range paths {
		if ctx.Err() != nil {
			return nil, false
		}
		var text string
		if ws := c.Workspace(); ws != nil {
			d, err := ws.Read(p)
			if err != nil {
				continue
			}
			text = d.Text
		} else {
			var d struct{ Text string }
			if c.Call(ctx, "workspace.readFile", client.Params{"path": p}, &d) != nil {
				continue
			}
			text = d.Text
		}
		total += len(text)
		if total > 64<<20 {
			return matches, true
		}
		line := 0
		for body := range strings.SplitSeq(text, "\n") {
			line++
			if strings.Contains(strings.ToLower(body), query) {
				snippet := []rune(strings.TrimSpace(body))
				matches = append(matches, fileMatch{p, string(snippet[:min(180, len(snippet))]), line})
				if len(matches) == 200 {
					return matches, true
				}
			}
		}
	}
	return matches, false
}
func (w *Window) searchWorkspace(content bool) {
	if w.peer == nil || w.dialog.Peek() != nil {
		return
	}
	c := w.peer
	title := "Quick open"
	if content {
		title = "Search workspace"
	}
	w.show(tr(title), 710, func() {
		ctx, cancel := context.WithCancel(w.link)
		ui.OnCleanup(cancel)
		matches := ui.NewSignalFunc[[]fileMatch](nil, slices.Equal)
		query := ui.NewSignal("")
		status := ui.NewSignal(tr("Loading…"))
		index := ui.NewSignal(0)
		var files []string
		var stop context.CancelFunc
		refresh := func() {
			if stop != nil {
				stop()
			}
			index.Set(0)
			q := strings.TrimSpace(query.Peek())
			matches.Set(nil)
			if files == nil {
				return
			}
			if !content {
				var hits []fileMatch
				for _, name := range matchPaths(files, q) {
					hits = append(hits, fileMatch{name: name})
				}
				matches.Set(hits)
				status.Set(fmt.Sprintf(tr("%d files indexed"), len(files)))
				return
			}
			if q == "" {
				status.Set(tr("Search saved text in this workspace"))
				return
			}
			var child context.Context
			child, stop = context.WithCancel(ctx)
			status.Set(tr("Searching…"))
			go func() {
				select {
				case <-child.Done():
					return
				case <-time.After(230 * time.Millisecond):
				}
				results, partial := searchLines(child, c, files, q)
				w.post(child, func() {
					matches.Set(results)
					label := fmt.Sprintf(tr("%d results"), len(results))
					if partial || len(files) >= 12000 {
						label += " · " + tr("Partial results")
					}
					status.Set(label)
				})
			}()
		}
		go func() {
			idx, err := collectPaths(ctx, c, 12000, 30)
			w.post(ctx, func() {
				if err != nil {
					status.Set(err.Error())
					return
				}
				files = append([]string{}, idx.files...)
				refresh()
			})
		}()
		choose := func(hit fileMatch) {
			w.dismiss()
			w.openPanel("files")
			w.openDocument(hit.name, hit.line)
		}
		input := ui.SearchField(query)
		input.Placeholder(tr(title)).Label(tr(title)).Focus()
		input.OnChange(refresh).OnTextKey(func(k ui.TextKey) bool {
			list := matches.Peek()
			if len(list) == 0 || k.Mods != 0 {
				return false
			}
			i := min(index.Peek(), len(list)-1)
			switch k.Key {
			case ui.KeyDown:
				index.Set((i + 1) % len(list))
			case ui.KeyUp:
				index.Set((i + len(list) - 1) % len(list))
			case ui.KeyEnter:
				choose(list[i])
			default:
				return false
			}
			return true
		})
		ui.Text(status).Style(muted)
		ui.List(matches, func(r fileMatch) string { return fmt.Sprintf("%d/%s", r.line, r.name) }, func(r fileMatch, row ui.ListRow) {
			label := r.name
			if r.line > 0 {
				label += fmt.Sprintf(":%d", r.line)
			}
			active := func() bool { return row.Index() == index.Get() }
			el := ui.Button("").Label(label).Style(flat, s.MinWidth(0), s.Grow(1), s.Justify(s.Start), s.When(active, s.Background(tint))).OnClick(func() { choose(r) }).Children(func() {
				ui.Column().Style(s.MinWidth(0), s.Gap(3)).Children(func() {
					ui.Text(label).Style(ellipsis, s.FontSize(13))
					if r.snippet != "" {
						ui.Text(r.snippet).Style(ellipsis, muted)
					}
				})
			})
			ui.Watch(active, func(yes, _ bool) {
				if yes {
					el.ScrollIntoView(ui.ScrollIntoViewOptions{NearestContainer: true})
				}
			})
		}).Style(s.Height(345))
	})
}
