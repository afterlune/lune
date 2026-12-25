package core

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) pendingReply(ctx context.Context, sessionID string, cp *checkpointSummary) (*storage.ResumeInput, error) {
	if cp == nil || cp.Wait == "" {
		return nil, nil
	}
	inputs, err := c.replies.ResumeInputs(ctx, sessionID, cp.State.RunID)
	if err != nil {
		return nil, err
	}
	for _, v := range inputs {
		if v.InvocationID == cp.WaitOwner && v.CallID == cp.WaitID() {
			return &v, nil
		}
	}
	return nil, nil
}
