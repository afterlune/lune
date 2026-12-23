package storage

import (
	"context"
	"errors"
)

// ErrWorkspaceBusy reports that another task or rebind owns the workspace.
var ErrWorkspaceBusy = errors.New("workspace has active work")

// WorkspaceUse is a shared or exclusive ownership lease for one workspace.
type WorkspaceUse interface {
	Release(context.Context) error
}

// WorkspaceCoordinator prevents task execution from observing a workspace
// while its selected workspace binding is being replaced.
type WorkspaceCoordinator interface {
	AcquireWorkspaceUse(ctx context.Context, workspace string) (WorkspaceUse, error)
	TryAcquireWorkspaceRebind(ctx context.Context, workspace string) (WorkspaceUse, error)
}

// WorkspaceRebind is a prepared transition to a new workspace binding. Commit
// must not fail and must not perform fallible I/O; callers persist first and
// call Abort when any earlier step fails.
type WorkspaceRebind interface {
	Identity() string
	Commit()
	Abort()
}
