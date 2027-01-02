package workbench

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

func (w *Window) workspaceShown() {
	w.desktop.hidden.Set(false)
	if w.watchDirs != nil {
		w.refreshVisible(true)
	}
}

func (w *Window) monitorWorkspace(ctx context.Context) {
	dir := w.target.dir
	updates := make(chan []string, 1)
	w.watchDirs = updates
	w.watchFolders()
	w.jobWorkers.Add(1)
	go func() {
		defer w.jobWorkers.Done()
		watchWorkspace(ctx, dir, updates, func(list bool) {
			w.post(ctx, func() { w.refreshVisible(list) })
		})
	}()
}

func (w *Window) refreshVisible(list bool) {
	if w.desktop.hidden.Peek() {
		return
	}
	files := w.panelVisible("files")
	if w.panelVisible("git") || files {
		if w.git.loading {
			w.git.again = true
		} else {
			w.refreshGit(false)
		}
	}
	if files {
		if list {
			w.refreshFiles()
		} else {
			w.checkDocument()
		}
	} else if list {
		w.tree.version++
		w.tree.index.Set(nil)
		w.tree.indexing = false
		clear(w.tree.loading)
		clear(w.tree.dirs)
	}
}

// Only subscribe to displayed folders and the active editor, even in very
// large checkouts. The periodic fallback covers unexpanded subtrees.
func (w *Window) watchFolders() {
	if w.watchDirs == nil {
		return
	}
	dirs := []string{".", ".git"}
	activeDir := path.Dir(w.tree.file.Peek())
	if activeDir != "." {
		dirs = append(dirs, activeDir)
	}
	for _, row := range w.tree.entries.Peek() {
		if len(dirs) >= 128 {
			break
		}
		if row.open && row.kind == "directory" && row.path != activeDir {
			dirs = append(dirs, row.path)
		}
	}
	select {
	case <-w.watchDirs:
	default:
	}
	w.watchDirs <- dirs
}

func watchWorkspace(ctx context.Context, root string, updates <-chan []string, refresh func(bool)) {
	watcher, err := fsnotify.NewWatcher()
	var events <-chan fsnotify.Event
	var failures <-chan error
	if err == nil {
		defer watcher.Close()
		events, failures = watcher.Events, watcher.Errors
	}
	fallback := time.NewTicker(30 * time.Second)
	defer fallback.Stop()
	// Refresh promptly after a quiet burst, but keep the original upper
	// bound even if a build writes continuously.
	const quiet = 65 * time.Millisecond
	const maxBatch = 280 * time.Millisecond
	var batch <-chan time.Time
	var last, deadline time.Time
	schedule := func() {
		last = time.Now()
		if batch == nil {
			deadline = last.Add(maxBatch)
			batch = time.After(quiet)
		}
	}
	var list bool
	for {
		select {
		case <-ctx.Done():
			return
		case dirs := <-updates:
			if watcher == nil {
				continue
			}
			have := map[string]bool{}
			for _, dir := range watcher.WatchList() {
				have[dir] = true
			}
			for _, dir := range dirs {
				if !filepath.IsLocal(dir) {
					continue
				}
				abs := filepath.Join(root, filepath.FromSlash(dir))
				if !have[abs] {
					info, e := os.Lstat(abs)
					if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						continue
					}
					resolved, e := filepath.EvalSymlinks(abs)
					if e != nil || (resolved != abs && (runtime.GOOS != "windows" || !strings.EqualFold(resolved, abs))) {
						continue
					}
					_ = watcher.Add(abs)
				}
				delete(have, abs)
			}
			for left := range have {
				_ = watcher.Remove(left)
			}
		case <-fallback.C:
			// A dropped create/rename needs a directory reload, not just an editor check.
			refresh(true)
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if event.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename|fsnotify.Write) == 0 {
				continue
			}
			if filepath.Dir(event.Name) == filepath.Join(root, ".git") {
				switch filepath.Base(event.Name) {
				case "HEAD":
					// A branch switch can change unwatched subtrees.
					list = true
				case "index", "packed-refs":
				default:
					continue
				}
			} else {
				list = list || event.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
			}
			schedule()
		case _, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			list = true
			schedule()
		case <-batch:
			if wait := min(time.Until(last.Add(quiet)), time.Until(deadline)); wait > 0 {
				batch = time.After(wait)
				continue
			}
			batch = nil
			refresh(list)
			list = false
		}
	}
}
