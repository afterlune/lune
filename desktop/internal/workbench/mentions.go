package workbench

import (
	"cmp"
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
	ignore := map[string]bool{".git": true, ".lune": true, "node_modules": true, "vendor": true, "build": true, "dist": true, "out": true, "target": true, "__pycache__": true, ".next": true, ".nuxt": true, ".venv": true, "venv": true, ".cache": true, ".turbo": true}
	index := &pathIndex{}
	dirs := []string{""}
	for len(dirs) > 0 && len(index.paths) < 600 {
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
					if strings.Count(p, "/") < 4 {
						dirs = append(dirs, p)
					}
				}
				index.paths = append(index.paths, p)
				if item.Kind == "file" {
					index.files = append(index.files, p)
				}
				if len(index.paths) == 600 {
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
	var hits []hit
	for _, p := range index {
		name := strings.ToLower(p)
		score := 0
		switch {
		case strings.HasPrefix(path.Base(name), q):
			score = 100
		case strings.Contains(name, q):
			score = 65
		default:
			rest := []rune(q)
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
		hits = append(hits, hit{p, score - strings.Count(p, "/")})
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.score, a.score) })
	var out []string
	for _, h := range hits[:min(12, len(hits))] {
		out = append(out, h.path)
	}
	return out
}

func (w *Window) candidates() {
	if w.peer == nil || w.composerInput == nil || !w.composerInput.Valid() {
		return
	}
	f := w.tree
	f.choice.Set(0)
	start, end := w.composerInput.TextSelection()
	_, query, ok := mention(w.input.Peek(), end)
	if !ok || start != end {
		f.matches.Set(nil)
		return
	}
	if index := f.index.Peek(); index != nil {
		f.matches.Set(matchPaths(index.paths, query))
		return
	}
	w.loadPathIndex()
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
			ui.Button(paths[j]).Style(flat, s.Justify(s.Start), s.When(i == j, s.Background(tint))).OnClick(func() { w.insertMention(paths[j]) })
		}
	})
}
