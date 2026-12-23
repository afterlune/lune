package runtime

import (
	"context"

	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) pendingReply(ctx context.Context, sessionID string) (*storage.ResumeInput, error) {
	cp, err := c.checkpoints.CheckpointForSession(ctx, sessionID)
	if err != nil || cp.Wait == "" {
		return nil, err
	}
	inputs, err := c.sessions.ResumeInputs(ctx, sessionID, cp.State.RunID)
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
