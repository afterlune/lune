// Package resume discovers terminal sessions without starting workspace services.
package resume

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/adapters/storage/sqlite"
	"github.com/afterlune/lune/internal/settings"
	"github.com/afterlune/lune/internal/terminaltext"
)

type Target struct{ Workspace, ID string }

// Switch returns control to the application so it can restart workspace services.
type Switch struct{ From, To Target }

func (s *Switch) Error() string { return fmt.Sprintf("resume %s in %s", s.To.ID, s.To.Workspace) }

func Local(ctx context.Context, client *core.Core) ([]core.Session, error) {
	entries, err := client.ListSessionIndex(ctx, false)
	if err != nil {
		return nil, err
	}
	items := make([]core.Session, 0, len(entries))
	for _, e := range entries {
		items = append(items, core.Session{Workspace: client.Workspace(), ID: e.ID, Title: e.Title, UpdatedAt: e.UpdatedAt})
	}
	return items, nil
}

func List(ctx context.Context, current string, all bool) ([]core.Session, int, error) {
	paths := []string{current}
	if all {
		store, err := settings.OpenUser()
		if err != nil {
			return nil, 0, err
		}
		paths, err = store.KnownWorkspaces(ctx, current)
		store.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	return collect(ctx, paths)
}

func collect(ctx context.Context, paths []string) ([]core.Session, int, error) {
	var items []core.Session
	var skipped int
	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string)
	for range min(4, len(paths)) {
		wg.Go(func() {
			for path := range jobs {
				dbPath := filepath.Join(path, ".lune", sqlite.DatabaseFile)
				// A remembered directory need not have a session database.
				if _, err := os.Stat(dbPath); os.IsNotExist(err) {
					continue
				}
				entries, err := sqlite.ReadSessionIndex(ctx, dbPath, path)
				mu.Lock()
				if err != nil {
					skipped++
				} else {
					for _, e := range entries {
						items = append(items, core.Session{Workspace: path, ID: e.ID, Title: e.Title, UpdatedAt: e.UpdatedAt})
					}
				}
				mu.Unlock()
			}
		})
	}
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		jobs <- path
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		if a.Workspace != b.Workspace {
			return a.Workspace < b.Workspace
		}
		return a.ID < b.ID
	})
	return items, skipped, nil
}

func Resolve(items []core.Session, prefix string) (Target, error) {
	var matches []Target
	for _, s := range items {
		if strings.HasPrefix(strings.ToLower(s.ID), strings.ToLower(prefix)) {
			matches = append(matches, Target{s.Workspace, s.ID})
		}
	}
	switch len(matches) {
	case 0:
		return Target{}, fmt.Errorf("no session matching %q", prefix)
	case 1:
		return matches[0], nil
	}
	var paths []string
	for _, m := range matches {
		paths = append(paths, fmt.Sprintf("%q (%q)", m.ID, m.Workspace))
	}
	return Target{}, fmt.Errorf("ambiguous session %q: %s", prefix, strings.Join(paths, ", "))
}

// Lookup prints the list if no prefix is supplied.
func Lookup(ctx context.Context, workspace string, all bool, prefix string, out, stderr io.Writer) (Target, error) {
	items, skipped, err := List(ctx, workspace, all)
	if err != nil {
		return Target{}, err
	}
	if skipped > 0 {
		fmt.Fprintf(stderr, "Skipped %d unreadable workspace(s)\n", skipped)
	}
	if prefix != "" {
		return Resolve(items, prefix)
	}
	printList(out, items)
	return Target{}, nil
}

func printList(out io.Writer, items []core.Session) {
	if len(items) == 0 {
		fmt.Fprintln(out, "No saved sessions.")
		return
	}
	for _, s := range items {
		fmt.Fprintf(out, "%s  %s  %s  %s\n", terminaltext.Sanitize(s.ID), s.UpdatedAt.Local().Format("2006-01-02 15:04"), terminaltext.Sanitize(s.Title), terminaltext.Sanitize(s.Workspace))
	}
}
