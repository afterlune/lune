package core

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

// TaskChanges returns confirmed built-in workspace file writes in one execution.
// An empty execution ID selects the latest non-queued execution. Subsequent
// pages must pin the returned ID. Active executions can change between reads.
func (c *Core) TaskChanges(ctx context.Context, sessionID, executionID, after string, limit int) (taskdiff.Page, error) {
	if limit < 0 || limit > taskdiff.MaxPage || after != "" && executionID == "" {
		return taskdiff.Page{}, errors.New("invalid task changes cursor or limit")
	}
	if limit == 0 {
		limit = taskdiff.MaxPage
	}
	saved, err := c.SessionMetadata(ctx, sessionID)
	if err != nil {
		return taskdiff.Page{}, err
	}
	if saved.RequiresRebind {
		return taskdiff.Page{}, ErrWorkspaceIdentityMismatch
	}
	p, err := c.invocations.TaskChanges(ctx, sessionID, executionID, after, limit)
	if errors.Is(err, storage.ErrNotFound) {
		if executionID == "" {
			return p, nil
		}
		return p, ErrTurnNotFound
	}
	return p, err
}
