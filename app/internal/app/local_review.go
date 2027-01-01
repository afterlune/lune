package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/adapters/storage/sqlite/stateformat"
	"github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/filelock"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

// Isolation is an identity-checked association, not a user-supplied destination.
type Isolation struct {
	ID, Origin, Tree string
	Created          int64
}

// Isolations includes detached checkouts whose original workspace was closed.
func (h *LocalHost) Isolations(ctx context.Context) ([]Isolation, error) {
	if err := h.acquire(); err != nil {
		return nil, err
	}
	defer h.users.Done()
	spaces, err := h.spaces.store.ListWorkspaces(false)
	if err != nil {
		return nil, err
	}
	var rows []Isolation
	for _, s := range spaces {
		state, err := workspace.StateDir(s.Path)
		if err != nil {
			continue
		}
		dir := filepath.Join(state, "isolations")
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || !e.Type().IsRegular() {
				continue
			}
			c, err := openCheckout(s.Path, dir, id)
			if err != nil {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			rows = append(rows, Isolation{ID: id, Origin: c.Origin, Tree: c.Tree, Created: info.ModTime().UnixMilli()})
		}
	}
	slices.SortFunc(rows, func(a, b Isolation) int { return strings.Compare(a.Tree, b.Tree) })
	return rows, nil
}

// Pin the host and workspace while a local operation runs. A GUI disconnect
// cannot cause the database to close under a previously admitted operation.
func (p *LocalSession) withProject(ctx context.Context, run func(*os.Root, string, string) error) error {
	if err := p.owner.acquire(); err != nil {
		return err
	}
	defer p.owner.users.Done()
	w, e := p.owner.spaces, p.entry
	w.lifecycleMu.Lock()
	if w.entries[e.workspace.ID] != e || p.ctx.Err() != nil {
		w.lifecycleMu.Unlock()
		return errors.New("workspace disconnected")
	}
	e.attached++
	w.lifecycleMu.Unlock()
	defer func() { w.lifecycleMu.Lock(); e.attached--; w.lifecycleMu.Unlock() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := p.Workspace.Directory("")
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(info, e.info) {
		return errors.New("workspace identity changed")
	}
	state := e.core.StateDir()
	dir := filepath.Join(state, "isolations")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := filelock.AcquireFileLockWithTimeout(filepath.Join(dir, "lock"), time.Second)
	if err != nil {
		return err
	}
	defer lock.Close()
	return run(root, state, dir)
}

func (p *LocalSession) CreateIsolation(ctx context.Context) (Isolation, error) {
	var v Isolation
	err := p.withProject(ctx, func(root *os.Root, state, dir string) error {
		tree, err := createCheckout(ctx, root, dir)
		if err != nil {
			return err
		}
		v = Isolation{ID: filepath.Base(tree), Origin: root.Name(), Tree: tree, Created: time.Now().UnixMilli()}
		return nil
	})
	return v, err
}

func (p *LocalSession) withCheckout(ctx context.Context, id string, run func(checkout, *os.Root, *os.Root, string) error) error {
	return p.withProject(ctx, func(root *os.Root, state, dir string) error {
		c, err := openCheckout(root.Name(), dir, id)
		if err != nil {
			return err
		}
		tree, err := os.OpenRoot(c.Tree)
		if err != nil {
			return err
		}
		defer tree.Close()
		return run(c, root, tree, state)
	})
}

// IsolationChanges returns metadata for every changed file. Only load the
// selected file's text for comparison, keeping the entire tree off the UI heap.
func (p *LocalSession) IsolationChanges(ctx context.Context, id string) ([]FileReview, error) {
	var files []FileReview
	err := p.withCheckout(ctx, id, func(c checkout, source, tree *os.Root, state string) error {
		return c.changes(ctx, source, tree, state, func(v FileReview) error {
			if v.Reason == "" {
				if d := taskdiff.Preview(v.Path, v.Before, v.After); d != nil {
					f := d.Changes[0]
					v.Added, v.Removed = f.Added, f.Removed
				}
			}
			v.Before, v.After = "", ""
			files = append(files, v)
			return nil
		})
	})
	return files, err
}
func (p *LocalSession) PreviewIsolation(ctx context.Context, id string, item FileReview) (FileReview, error) {
	var v FileReview
	err := p.withCheckout(ctx, id, func(c checkout, source, tree *os.Root, state string) error {
		var err error
		v, err = c.inspect(source, tree, state, filepath.FromSlash(item.Path))
		if err == nil && (item.origin != v.origin || item.tree != v.tree) {
			return errors.New("file changed after review")
		}
		return err
	})
	return v, err
}
func (p *LocalSession) ApplyIsolation(ctx context.Context, id string, item FileReview) error {
	return p.withCheckout(ctx, id, func(c checkout, root, tree *os.Root, state string) error {
		if item.Reason != "" {
			return errors.New("file is not eligible for publication")
		}
		return c.publish(ctx, root, tree, state, item)
	})
}

func discardCheckout(ctx context.Context, origin, dir, id string) error {
	c, err := openCheckout(origin, dir, id)
	if err != nil {
		return err
	}
	state, err := workspace.StateDir(c.Tree)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return err
	}
	lock, err := stateformat.OpenExclusive(state)
	if err != nil {
		return errors.New("close the isolated workspace in all windows before deleting")
	}
	defer lock.Close()
	if err = session.CheckDiscardable(ctx, filepath.Join(state, stateformat.DatabaseFile)); err != nil {
		return err
	}
	if _, err = openCheckout(origin, dir, id); err != nil {
		return err
	}
	if _, err = gitIn(origin, "worktree", "remove", "--force", c.Tree); err != nil {
		return err
	}
	return os.Remove(filepath.Join(dir, id+".json"))
}

// DiscardIsolation requires an independent confirmation of the checkout ID.
func (p *LocalSession) DiscardIsolation(ctx context.Context, id, confirmation string) error {
	if id == "" || id != confirmation {
		return errors.New("isolation confirmation did not match")
	}
	return p.withProject(ctx, func(root *os.Root, state, dir string) error {
		return discardCheckout(ctx, root.Name(), dir, id)
	})
}

func (p *LocalSession) restore(ctx context.Context, id, execution, name string, apply *FileReview) (FileReview, error) {
	var v FileReview
	err := p.withProject(ctx, func(root *os.Root, state, dir string) error {
		rt, err := p.entry.core.OpenSessionRuntimeReadOnly(ctx, id)
		if err != nil {
			return err
		}
		defer rt.Close(context.Background())
		view, err := rt.ControlView(ctx)
		if err != nil {
			return err
		}
		if view.State.Task.Status != core.TaskIdle || len(view.State.Queue) != 0 {
			return errWebWorkspaceBusy
		}
		if apply != nil {
			return restoreFile(ctx, root, state, id, execution, *apply)
		}
		v, err = restoreReview(ctx, root, state, id, execution, filepath.FromSlash(name))
		return err
	})
	return v, err
}
func (p *LocalSession) PreviewRestore(ctx context.Context, id, execution, name string) (FileReview, error) {
	return p.restore(ctx, id, execution, name, nil)
}
func (p *LocalSession) Restore(ctx context.Context, id, execution string, shown FileReview) error {
	_, err := p.restore(ctx, id, execution, shown.Path, &shown)
	return err
}
