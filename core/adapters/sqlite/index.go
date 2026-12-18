// Package sqlite provides read-only access to local session metadata.
package sqlite

import (
	"context"

	"github.com/afterlune/lune/core/internal/session"
	"github.com/afterlune/lune/core/storage"
)

// ReadSessionIndex lists unarchived sessions without starting a runtime.
func ReadSessionIndex(ctx context.Context, path, workspace string) ([]storage.IndexEntry, error) {
	return session.ReadIndex(ctx, path, workspace)
}
