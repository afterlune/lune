package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/afterlune/lune/app/internal/host/storage"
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

func (c *Core) workspaceBindingState() (active string, changed bool, err error) {
	if c == nil || c.workspaceLess || c.workspace == "" {
		return "", false, nil
	}
	stored := c.storedWorkspaceIdentity()
	if c.workspaceIdentityResolver == nil {
		return stored, false, nil
	}
	id, err := c.workspaceIdentityResolver()
	if err != nil {
		return "", false, fmt.Errorf("resolve workspace identity: %w", err)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", false, errors.New("workspace identity resolver returned an empty identity")
	}
	return stored, id != stored, nil
}

func (c *Core) observedWorkspaceIdentity() (string, error) {
	stored, changed, err := c.workspaceBindingState()
	if err != nil {
		return "", err
	}
	if changed {
		return "", fmt.Errorf("%w: workspace at %q is no longer bound to the active runtime; rebind the session before continuing", ErrWorkspaceIdentityMismatch, c.workspace)
	}
	return stored, nil
}

func (c *Core) sessionRequiresRebind(boundIdentity string) bool {
	active, changed, err := c.workspaceBindingState()
	if err != nil {
		return true
	}
	if active == "" {
		return boundIdentity != ""
	}
	return changed || boundIdentity == "" || boundIdentity != active
}

func (c *Core) verifySessionWorkspaceIdentity(saved Session) error {
	currentID, err := c.observedWorkspaceIdentity()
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

func (c *Core) resolveRebindIdentity(ctx context.Context) (storage.WorkspaceRebind, string, error) {
	if c.prepareWorkspaceRebind == nil {
		if c.workspaceIdentityResolver == nil {
			return nil, c.storedWorkspaceIdentity(), nil
		}
		id, err := c.workspaceIdentityResolver()
		if err != nil {
			return nil, "", fmt.Errorf("resolve workspace identity: %w", err)
		}
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, "", errors.New("workspace identity resolver returned an empty identity")
		}
		return nil, id, nil
	}
	prepared, err := c.prepareWorkspaceRebind(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("prepare workspace rebind: %w", err)
	}
	if prepared == nil {
		return nil, "", errors.New("workspace rebind provider returned no binding")
	}
	id := strings.TrimSpace(prepared.Identity())
	if id == "" {
		prepared.Abort()
		return nil, "", errors.New("workspace rebind provider returned an empty identity")
	}
	return prepared, id, nil
}

// RebindSession explicitly rebinds an idle session to the current workspace
// identity. All work that can fail happens before the workspace binding is
// committed, and no local or shared-store task may run during the transition.
func (c *Core) RebindSession(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return Session{}, errors.New("core, context, and session id are required")
	}
	var rebound Session
	err := c.withSessionLock(sessionID, func() error {
		leasedCtx := c.withSessionLeaseContext(ctx, sessionID)
		if !c.runtimeConfigMu.TryLock() {
			return fmt.Errorf("%w: cannot rebind while another task is running", storage.ErrWorkspaceBusy)
		}
		defer c.runtimeConfigMu.Unlock()

		var coordinatorUse storage.WorkspaceUse
		if c.workspaceCoordinator != nil && c.workspace != "" {
			var err error
			coordinatorUse, err = c.workspaceCoordinator.TryAcquireWorkspaceRebind(leasedCtx, c.workspace)
			if errors.Is(err, storage.ErrWorkspaceBusy) {
				return fmt.Errorf("%w: another process is using the workspace", storage.ErrWorkspaceBusy)
			}
			if err != nil {
				return fmt.Errorf("acquire workspace rebind lease: %w", err)
			}
			defer func() { _ = coordinatorUse.Release(context.WithoutCancel(leasedCtx)) }()
		}

		c.mu.RLock()
		closed := c.closed || c.closing
		running := c.sessionIsRunningLocked(sessionID) || c.hasRunningTasksLocked()
		c.mu.RUnlock()
		if closed {
			return errors.New("core is closed")
		}
		if running {
			return fmt.Errorf("%w: wait for all workspace tasks to finish", storage.ErrWorkspaceBusy)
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

		prepared, newID, err := c.resolveRebindIdentity(leasedCtx)
		if err != nil {
			return err
		}
		committed := false
		if prepared != nil {
			defer func() {
				if !committed {
					prepared.Abort()
				}
			}()
		}

		saved.ID = snapshot.ID
		saved.Workspace = c.workspace
		saved.UpdatedAt = snapshot.UpdatedAt
		saved.WorkspaceIdentity = newID
		saved.Approvals = nil
		saved.PathGrants = nil
		saved.ModelContext = nil
		saved.ModelContextKey = ""
		saved.AgentContext = nil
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
		if prepared != nil {
			prepared.Commit()
			committed = true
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
