package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"

	"github.com/afterlune/lune/core/storage"
	"github.com/jackc/pgx/v5"
)

// AcquireWorkspaceUse holds a PostgreSQL shared advisory lock for task execution.
func (s *Store) AcquireWorkspaceUse(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if s == nil || s.pool == nil || workspace == "" {
		return nil, errors.New("postgres store and workspace are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	key := workspaceLockKey(workspace)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1)`, key); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return &pgWorkspaceUse{conn: conn, key: key, shared: true}, nil
}

// TryAcquireWorkspaceRebind takes a PostgreSQL exclusive advisory lock without waiting.
func (s *Store) TryAcquireWorkspaceRebind(ctx context.Context, workspace string) (storage.WorkspaceUse, error) {
	if s == nil || s.pool == nil || workspace == "" {
		return nil, errors.New("postgres store and workspace are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	key := workspaceLockKey(workspace)
	var acquired bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired); err != nil {
		_ = conn.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	if !acquired {
		_ = conn.Close(ctx)
		return nil, storage.ErrWorkspaceBusy
	}
	return &pgWorkspaceUse{conn: conn, key: key}, nil
}

func workspaceLockKey(workspace string) int64 {
	sum := sha256.Sum256([]byte("lune-workspace-use\x00" + workspace))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

type pgWorkspaceUse struct {
	conn     *pgx.Conn
	key      int64
	shared   bool
	once     sync.Once
	releaseE error
}

func (u *pgWorkspaceUse) Release(ctx context.Context) error {
	if u == nil || u.conn == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	u.once.Do(func() {
		statement := `SELECT pg_advisory_unlock($1)`
		if u.shared {
			statement = `SELECT pg_advisory_unlock_shared($1)`
		}
		_, u.releaseE = u.conn.Exec(ctx, statement, u.key)
		u.releaseE = errors.Join(u.releaseE, u.conn.Close(ctx))
		u.conn = nil
	})
	return u.releaseE
}
