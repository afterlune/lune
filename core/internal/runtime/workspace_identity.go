package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (c *Core) storedWorkspaceIdentity() string {
	if c == nil {
		return ""
	}
	if p := c.workspaceIdentity.Load(); p != nil {
		return *p
	}
	return ""
}

func (c *Core) storeWorkspaceIdentity(id string) {
	if c == nil {
		return
	}
	copied := id
	c.workspaceIdentity.Store(&copied)
}

func (c *Core) currentWorkspaceIdentity() (string, error) {
	if c == nil || c.workspaceLess || c.workspace == "" {
		return "", nil
	}
	if c.workspaceIdentityResolver != nil {
		id, err := c.workspaceIdentityResolver()
		if err != nil {
			return "", fmt.Errorf("resolve workspace identity: %w", err)
		}
		id = strings.TrimSpace(id)
		if id == "" {
			return "", errors.New("workspace identity resolver returned an empty identity")
		}
		return id, nil
	}
	return c.storedWorkspaceIdentity(), nil
}

func (c *Core) verifySessionWorkspaceIdentity(saved Session) error {
	currentID, err := c.currentWorkspaceIdentity()
	if err != nil {
		return err
	}
	if currentID == "" {
		if saved.WorkspaceIdentity != "" {
			return fmt.Errorf("%w: session %q requires workspace identity %q, but none is configured", ErrWorkspaceIdentityMismatch, saved.ID, saved.WorkspaceIdentity)
		}
		return nil
	}
	if saved.WorkspaceIdentity == "" {
		return fmt.Errorf("%w: session %q is missing workspace identity binding for %q", ErrWorkspaceIdentityMismatch, saved.ID, c.workspace)
	}
	if saved.WorkspaceIdentity != currentID {
		return fmt.Errorf("%w: session %q was bound to a different directory at %q", ErrWorkspaceIdentityMismatch, saved.ID, c.workspace)
	}
	return nil
}

// RebindSession explicitly rebinds an idle session to the current workspace
// identity, invokes the optional OnWorkspaceRebind hook before persisting,
// clears all persisted approvals, path grants, and provider continuation
// context, and updates the runtime and tool registry identity.
func (c *Core) RebindSession(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	var rebound Session
	err := c.withSessionLock(sessionID, func() error {
		leasedCtx := c.withSessionLeaseContext(ctx, sessionID)
		c.mu.RLock()
		closed := c.closed || c.closing
		running := c.sessionIsRunningLocked(sessionID)
		c.mu.RUnlock()
		if closed {
			return errors.New("core is closed")
		}
		if running {
			return errors.New("cannot rebind a session while its task is running")
		}
		queued, err := c.sessions.QueuedTurns(leasedCtx, sessionID)
		if err != nil {
			return err
		}
		if len(queued) > 0 {
			return errors.New("cannot rebind a session while queued or paused work exists")
		}
		if _, hasPending, err := c.pendingState(leasedCtx, sessionID); err != nil {
			return fmt.Errorf("inspect paused task state: %w", err)
		} else if hasPending {
			return errors.New("cannot rebind a session with paused task state")
		}
		snapshot, err := c.sessions.Get(leasedCtx, sessionID, c.workspace)
		if err != nil {
			return err
		}
		var saved Session
		if err := json.Unmarshal(snapshot.Data, &saved); err != nil {
			return fmt.Errorf("decode session %q: %w", sessionID, err)
		}
		if saved.DataVersion != CurrentSessionDataVersion {
			return fmt.Errorf("session %q has unsupported data version %d (expected %d)", sessionID, saved.DataVersion, CurrentSessionDataVersion)
		}
		newID, err := c.currentWorkspaceIdentity()
		if err != nil {
			return err
		}
		if c.onWorkspaceRebind != nil {
			if err := c.onWorkspaceRebind(leasedCtx); err != nil {
				return fmt.Errorf("rebind workspace hooks: %w", err)
			}
		}
		saved.ID = snapshot.ID
		saved.Workspace = c.workspace
		saved.UpdatedAt = snapshot.UpdatedAt
		saved.WorkspaceIdentity = newID
		saved.Approvals = nil
		saved.PathGrants = nil
		saved.ModelContext = nil
		saved.ModelContextKey = ""
		replacement, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		replaced, err := c.sessions.ReplaceDataIfUnchanged(leasedCtx, sessionID, c.workspace, snapshot.Data, replacement)
		if err != nil {
			return err
		}
		if !replaced {
			return errors.New("session changed concurrently during rebind")
		}
		c.storeWorkspaceIdentity(newID)
		if c.registry != nil {
			c.registry.SetWorkspaceIdentity(newID)
		}
		if len(saved.History) == 0 {
			saved.History = json.RawMessage(`null`)
		}
		rebound = publicSession(saved)
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	return rebound, nil
}
