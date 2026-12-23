package memory

import (
	"context"
	"errors"
	"sync"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// WorkspaceCoordinator coordinates workspace use within one process.
type WorkspaceCoordinator struct {
	mu      sync.Mutex
	entries map[string]*workspaceCoordEntry
}

type workspaceCoordEntry struct {
	mu      sync.Mutex
	readers int
	rebind  bool
	changed chan struct{}
}

var _ storage.WorkspaceCoordinator = (*WorkspaceCoordinator)(nil)

// NewWorkspaceCoordinator creates an empty process-local coordinator.
func NewWorkspaceCoordinator() *WorkspaceCoordinator {
	return &WorkspaceCoordinator{entries: make(map[string]*workspaceCoordEntry)}
}

func (c *WorkspaceCoordinator) entry(workspace string) (*workspaceCoordEntry, error) {
	if c == nil || workspace == "" {
		return nil, errors.New("workspace coordinator and workspace are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*workspaceCoordEntry)
	}
	entry := c.entries[workspace]
	if entry == nil {
		entry = &workspaceCoordEntry{changed: make(chan struct{})}
		c.entries[workspace] = entry
	}
	return entry, nil
}

// AcquireWorkspaceUse takes a shared lease for task execution.
func (c *WorkspaceCoordinator) AcquireWorkspaceUse(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := c.entry(workspace)
	if err != nil {
		return nil, err
	}
	for {
		entry.mu.Lock()
		if !entry.rebind {
			entry.readers++
			entry.mu.Unlock()
			return &workspaceUse{release: func() { entry.releaseUse() }}, nil
		}
		changed := entry.changed
		entry.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// TryAcquireWorkspaceRebind takes an exclusive lease without waiting for tasks.
func (c *WorkspaceCoordinator) TryAcquireWorkspaceRebind(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := c.entry(workspace)
	if err != nil {
		return nil, err
	}
	entry.mu.Lock()
	if entry.rebind || entry.readers > 0 {
		entry.mu.Unlock()
		return nil, storage.ErrWorkspaceBusy
	}
	entry.rebind = true
	entry.mu.Unlock()
	return &workspaceUse{release: func() { entry.releaseRebind() }}, nil
}

func (e *workspaceCoordEntry) releaseUse() {
	e.mu.Lock()
	e.readers--
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *workspaceCoordEntry) releaseRebind() {
	e.mu.Lock()
	e.rebind = false
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

type workspaceUse struct {
	once    sync.Once
	release func()
}

func (u *workspaceUse) Release(context.Context) error {
	if u == nil {
		return nil
	}
	u.once.Do(func() {
		if u.release != nil {
			u.release()
		}
	})
	return nil
}
