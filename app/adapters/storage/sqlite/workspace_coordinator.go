package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/afterlune/lune/app/adapters/storage/sqlite/session"
	"github.com/afterlune/lune/app/internal/host/storage"
)

const workspaceUseLockFile = ".workspace-use.lock"

// AcquireWorkspaceUse takes a process-shared lease for task execution.
func (s *Store) AcquireWorkspaceUse(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if s == nil || s.stateDir == "" || workspace == "" {
		return nil, errors.New("sqlite state store and workspace are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	path := filepath.Join(s.stateDir, workspaceUseLockFile)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lock, err := session.AcquireSharedFileLock(path)
		if err == nil {
			return &fileWorkspaceUse{lock: lock}, nil
		}
		if !errors.Is(err, session.ErrFileLockInUse) {
			return nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// TryAcquireWorkspaceRebind takes an exclusive lease without waiting.
func (s *Store) TryAcquireWorkspaceRebind(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if s == nil || s.stateDir == "" || workspace == "" {
		return nil, errors.New("sqlite state store and workspace are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lock, err := session.AcquireFileLock(filepath.Join(s.stateDir, workspaceUseLockFile))
	if errors.Is(err, session.ErrFileLockInUse) {
		return nil, storage.ErrWorkspaceBusy
	}
	if err != nil {
		return nil, err
	}
	return &fileWorkspaceUse{lock: lock}, nil
}

type fileWorkspaceUse struct {
	lock *session.FileLock
}

func (u *fileWorkspaceUse) Release(context.Context) error {
	if u == nil || u.lock == nil {
		return nil
	}
	return u.lock.Close()
}
