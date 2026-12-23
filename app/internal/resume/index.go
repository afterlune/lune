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

	"github.com/afterlune/lune/app/adapters/storage/sqlite"
	core "github.com/afterlune/lune/app/internal/host"
	codingworkspace "github.com/afterlune/lune/app/extensions/coding/workspace"
	"github.com/afterlune/lune/app/internal/terminaltext"
)

type Target struct {
	Workspace, ID  string
	RequiresRebind bool
}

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
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !all {
		canonical, err := codingworkspace.CanonicalPath(current)
		if err != nil {
			return nil, 0, err
		}
		stateDir, err := codingworkspace.StateDir(canonical)
		if err != nil {
			return nil, 0, err
		}
		dbPath := filepath.Join(stateDir, sqlite.DatabaseFile)
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			return nil, 0, nil
		}
		entries, err := sqlite.ReadSessionIndex(ctx, dbPath, canonical)
		if err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			return nil, 1, nil
		}
		items := make([]core.Session, 0, len(entries))
		for _, e := range entries {
			items = append(items, core.Session{Workspace: canonical, ID: e.ID, Title: e.Title, UpdatedAt: e.UpdatedAt, RequiresRebind: sessionRequiresRebind(canonical, e.WorkspaceIdentity)})
		}
		sortSessions(items)
		return items, 0, nil
	}

	root, err := codingworkspace.WorkspacesRootDir()
	if err != nil {
		return nil, 0, err
	}
	dirEntries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var dbPaths []string
	for _, entry := range dirEntries {
		if !entry.IsDir() {
			continue
		}
		dbPath := filepath.Join(root, entry.Name(), sqlite.DatabaseFile)
		if info, statErr := os.Stat(dbPath); statErr == nil && !info.IsDir() {
			dbPaths = append(dbPaths, dbPath)
		}
	}
	return collectAllDBs(ctx, dbPaths)
}

func collectAllDBs(ctx context.Context, dbPaths []string) ([]core.Session, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if len(dbPaths) == 0 {
		return nil, 0, nil
	}
	var items []core.Session
	var skipped int
	var mu sync.Mutex
	var wg sync.WaitGroup
	jobs := make(chan string)
	for range min(4, len(dbPaths)) {
		wg.Go(func() {
			for dbPath := range jobs {
				entries, err := sqlite.ReadAllSessionIndex(ctx, dbPath)
				mu.Lock()
				if err != nil {
					skipped++
				} else {
					for _, e := range entries {
						if strings.TrimSpace(e.Workspace) == "" {
							continue
						}
						items = append(items, core.Session{Workspace: e.Workspace, ID: e.ID, Title: e.Title, UpdatedAt: e.UpdatedAt, RequiresRebind: sessionRequiresRebind(e.Workspace, e.WorkspaceIdentity)})
					}
				}
				mu.Unlock()
			}
		})
	}
	for _, dbPath := range dbPaths {
		if ctx.Err() != nil {
			break
		}
		jobs <- dbPath
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	sortSessions(items)
	return items, skipped, nil
}

func sortSessions(items []core.Session) {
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
}

func sessionRequiresRebind(workspace, boundIdentity string) bool {
	id, err := codingworkspace.FilesystemIdentity(workspace)
	if err != nil || id == "" {
		return true
	}
	return boundIdentity == "" || boundIdentity != id
}

func Resolve(items []core.Session, prefix string) (Target, error) {
	var matches []Target
	for _, s := range items {
		if strings.HasPrefix(strings.ToLower(s.ID), strings.ToLower(prefix)) {
			matches = append(matches, Target{Workspace: s.Workspace, ID: s.ID, RequiresRebind: s.RequiresRebind})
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
		suffix := ""
		if s.RequiresRebind {
			suffix = "  [requires rebind]"
		}
		fmt.Fprintf(out, "%s  %s  %s  %s%s\n", terminaltext.Sanitize(s.ID), s.UpdatedAt.Local().Format("2006-01-02 15:04"), terminaltext.Sanitize(s.Title), terminaltext.Sanitize(s.Workspace), suffix)
	}
}
