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
	if list {
		w.tree.index.Set(nil)
	}
	if files {
		if list {
			w.refreshFiles()
		} else {
			w.checkDocument()
		}
	} else if list {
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
	if file := w.tree.file.Peek(); file != "" {
		if dir := path.Dir(file); dir != "." {
			dirs = append(dirs, dir)
		}
	}
	for dir, open := range w.tree.expanded {
		if open && dir != "" && len(dirs) < 128 {
			dirs = append(dirs, dir)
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
	var batch <-chan time.Time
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
			refresh(false)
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
				case "HEAD", "index", "packed-refs":
				default:
					continue
				}
			} else {
				list = list || event.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0
			}
			if batch == nil {
				batch = time.After(280 * time.Millisecond)
			}
		case _, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			list = true
			if batch == nil {
				batch = time.After(280 * time.Millisecond)
			}
		case <-batch:
			batch = nil
			refresh(list)
			list = false
		}
	}
}
