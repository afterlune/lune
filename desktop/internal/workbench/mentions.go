package workbench

import (
	"context"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func mention(text string, caret int) (int, string, bool) {
	r := []rune(text)
	if caret < 1 || caret > len(r) {
		return 0, "", false
	}
	i := caret - 1
	for i > 0 && !unicode.IsSpace(r[i-1]) {
		i--
	}
	if r[i] != '@' || slices.Contains(r[i+1:caret], '@') {
		return 0, "", false
	}
	return i, string(r[i+1 : caret]), true
}

type pathIndex struct{ paths, files []string }

// Build a small breadth-first index only on demand. The full, paged tree
// remains available for entries below the suggestion budget.
func indexPaths(ctx context.Context, c client.Caller) (*pathIndex, error) {
	return collectPaths(ctx, c, 600, 4)
}
func collectPaths(ctx context.Context, c client.Caller, limit, depth int) (*pathIndex, error) {
	ignore := map[string]bool{".git": true, ".lune": true, "node_modules": true, "vendor": true, "build": true, "dist": true, "out": true, "target": true, "__pycache__": true, ".next": true, ".nuxt": true, ".venv": true, "venv": true, ".cache": true, ".turbo": true}
	index := &pathIndex{}
	dirs := []string{""}
	for len(dirs) > 0 && len(index.paths) < limit {
		dir := dirs[0]
		dirs = dirs[1:]
		for offset := 0; ; {
			page, err := directory(ctx, c, dir, offset)
			if err != nil {
				if dir != "" && ctx.Err() == nil {
					break
				}
				return nil, err
			}
			for _, item := range page.Items {
				p := path.Join(dir, item.Name)
				if item.Kind == "directory" {
					if ignore[item.Name] {
						continue
					}
					if strings.Count(p, "/") < depth {
						dirs = append(dirs, p)
					}
				}
				index.paths = append(index.paths, p)
				if item.Kind == "file" {
					index.files = append(index.files, p)
				}
				if len(index.paths) == limit {
					return index, nil
				}
			}
			if !page.More {
				break
			}
			offset = page.NextOffset
		}
	}
	return index, nil
}

func matchPaths(index []string, q string) []string {
	q = strings.ToLower(q)
	type hit struct {
		path  string
		score int
	}
	// Keep only the visible results. Insert after equal scores so ties
	// preserve the breadth-first index order, including at the cutoff.
	const limit = 12
	hits := make([]hit, 0, limit)
	query := []rune(q)
	for _, p := range index {
		name := strings.ToLower(p)
		score := 0
		switch {
		case strings.HasPrefix(path.Base(name), q):
			score = 100
		case strings.Contains(name, q):
			score = 65
		default:
			rest := query
			for _, r := range name {
				if r == rest[0] {
					rest = rest[1:]
					if len(rest) == 0 {
						break
					}
				}
			}
			if len(rest) > 0 {
				continue
			}
		}
		score -= strings.Count(p, "/")
		i := len(hits)
		for i > 0 && hits[i-1].score < score {
			i--
		}
		if i < limit {
			hits = slices.Insert(hits[:min(len(hits), limit-1)], i, hit{p, score})
		}
	}
	if len(hits) == 0 {
		return nil
	}
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.path
	}
	return out
}

func (w *Window) candidates() {
	if w.peer == nil || w.composerInput == nil || !w.composerInput.Valid() {
		return
	}
	f := w.tree
	f.choice.Set(0)
	text := w.input.Peek()
	if !strings.Contains(text, "@") {
		f.matches.Set(nil)
		return
	}
	start, end := w.composerInput.TextSelection()
	_, query, ok := mention(text, end)
	if !ok || start != end {
		f.matches.Set(nil)
		return
	}
	var items []string
	for _, s := range w.sessions.Peek() {
		if s.ID != "" && !s.Archived && strings.Contains(strings.ToLower(sessionTitle(s)), strings.ToLower(query)) {
			items = append(items, "\x00"+s.ID)
			if len(items) == 3 {
				break
			}
		}
	}
	if index := f.index.Peek(); index != nil {
		items = append(items, matchPaths(index.paths, query)...)
	} else {
		w.loadPathIndex()
	}
	f.matches.Set(items)
}

func (w *Window) loadPathIndex() {
	f := w.tree
	if f.indexing || f.index.Peek() != nil || w.peer == nil || !slices.Contains(w.peer.Hello.Capabilities, "workspace.files") {
		return
	}
	f.indexing = true
	c, ctx, version := w.peer, w.link, f.version
	go func() {
		index, err := indexPaths(ctx, c)
		w.post(ctx, func() {
			if f.version != version {
				return
			}
			f.indexing = false
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			f.index.Set(index)
			w.candidates()
		})
	}()
}

func (w *Window) insertMention(p string) {
	field := w.composerInput
	_, end := field.TextSelection()
	if start, _, ok := mention(w.input.Peek(), end); ok {
		if id, ok := strings.CutPrefix(p, "\x00"); ok {
			w.tree.matches.Set(nil)
			w.quoteSession(id, start, end)
			return
		}
		field.SetTextSelection(start, end)
		w.insertPath(p)
	}
	w.tree.matches.Set(nil)
}

func (w *Window) mentionKey(k ui.TextKey) bool {
	f := w.tree
	paths := f.matches.Peek()
	if len(paths) == 0 || k.Mods != 0 {
		return false
	}
	i := f.choice.Peek()
	switch k.Key {
	case ui.KeyEnter, ui.KeyTab:
		w.insertMention(paths[i])
	case ui.KeyUp:
		f.choice.Set((len(paths) + i - 1) % len(paths))
	case ui.KeyDown:
		f.choice.Set((i + 1) % len(paths))
	case ui.KeyEscape:
		f.matches.Set(nil)
	default:
		return false
	}
	return true
}

func (w *Window) mentions() {
	ui.Dynamic(func() {
		f := w.tree
		paths := f.matches.Get()
		if len(paths) == 0 {
			return
		}
		i := f.choice.Get()
		first := max(0, min(len(paths)-4, i-2))
		for j := first; j < min(first+4, len(paths)); j++ {
			label := paths[j]
			if id, ok := strings.CutPrefix(label, "\x00"); ok {
				for _, item := range w.sessions.Get() {
					if item.ID == id {
						label = tr("Chat") + " · " + sessionTitle(item)
						break
					}
				}
			}
			ui.Button(label).Style(flat, s.Justify(s.Start), s.When(i == j, s.Background(tint))).OnClick(func() { w.insertMention(paths[j]) })
		}
	})
}

func (w *Window) quoteSession(id string, start, end int) {
	ctx, c, text := w.session, w.peer, w.input.Peek()
	if ctx == nil || c == nil {
		return
	}
	go func() {
		v, err := client.CommittedHistory(ctx, c, id)
		w.post(ctx, func() {
			if err != nil {
				w.notice.Set(err.Error())
				return
			}
			if w.input.Peek() != text {
				return
			}
			w.show(tr("Quote a message"), 620, func() {
				ui.Text(sessionTitle(v.Session)).Style(strong)
				ui.ScrollView().Style(s.MaxHeight(410)).Children(func() {
					for _, e := range slices.Backward(v.Entries) {
						if e.Item.Type != "message" || e.Item.Role != "user" && e.Item.Role != "assistant" {
							continue
						}
						body := content(e.Item.Content)
						if body == "" {
							body = content(e.Item.Parts)
						}
						if body == "" || internalPrompt(body) {
							continue
						}
						if e.ExecutionID != "" && e.Item.Role == "assistant" && !e.Narration {
							ui.Button(tr("Quote change summary")).Style(flat, muted, s.AlignSelf(s.Start)).OnClick(func() { w.quoteChanges(ctx, c, id, e.ExecutionID, sessionTitle(v.Session), start, end) })
						}
						ui.Button(body).Style(flat, s.MaxLines(3), s.Justify(s.Start), s.MinHeight(32)).OnClick(func() {
							w.dismiss()
							if w.input.Peek() != text || w.composerInput == nil || !w.composerInput.Valid() {
								return
							}
							if !w.addReference(reference{Title: sessionTitle(v.Session), Text: body}) {
								return
							}
							w.composerInput.ReplaceText(start, end, "")
							w.composerInput.Focus()
						})
					}
				})
			})
		})
	}()
}
