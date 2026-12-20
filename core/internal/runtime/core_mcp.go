package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	publictool "github.com/afterlune/lune/core/tool"
)

// WithIdleRuntimeConfigLock runs fn while holding the runtime configuration lock
// and after confirming the Core is open with no running tasks.
func (c *Core) WithIdleRuntimeConfigLock(action string, fn func() error) error {
	if c == nil {
		return errors.New("core is unavailable")
	}
	if action == "" {
		action = "change runtime configuration"
	}
	if !c.runtimeConfigMu.TryLock() {
		return fmt.Errorf("cannot %s while a task is running", action)
	}
	defer c.runtimeConfigMu.Unlock()
	c.mu.RLock()
	closed := c.closed || c.closing
	running := c.hasRunningTasksLocked()
	c.mu.RUnlock()
	if closed {
		return errors.New("core is closed")
	}
	if running {
		return fmt.Errorf("cannot %s while a task is running", action)
	}
	return fn()
}

// ErrUserInteractionUnsupported indicates the host client does not support interactive MCP callbacks.
var ErrUserInteractionUnsupported = errors.New("session client cannot display MCP user interaction")

func (c *Core) requestUserInteraction(ctx context.Context, agentID, serverName string, request json.RawMessage) (json.RawMessage, error) {
	identity := publictool.CallIdentityFromContext(ctx)
	c.mu.RLock()
	available := c.interactiveSessions[identity.SessionID]
	c.mu.RUnlock()
	if !available {
		return nil, ErrUserInteractionUnsupported
	}
	id, err := newID()
	if err != nil {
		return nil, fmt.Errorf("create user interaction ID: %w", err)
	}
	channel := make(chan userInteractionResult, 1)
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return nil, errors.New("core is closed")
	}
	interaction := UserInteractionRequest{ID: id, AgentID: agentID, ServerName: serverName, Request: append(json.RawMessage(nil), request...)}
	c.interactions[id] = pendingInteraction{response: channel, request: interaction, sessionID: identity.SessionID, taskID: identity.TaskID, executionID: identity.ExecutionID}
	c.mu.Unlock()
	c.emitWithContext(ctx, Event{Kind: EventUserInteractionRequired, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID,
		AgentID: agentID, Interaction: &interaction})
	select {
	case result := <-channel:
		return result.Response, result.Err
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.interactions, id)
		c.mu.Unlock()
		c.emitWithContext(ctx, Event{Kind: EventUserInteractionCancelled, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID,
			AgentID: agentID, InteractionID: id})
		return nil, ctx.Err()
	}
}

func (c *Core) resolveUserInteraction(sessionID, id string, response json.RawMessage) error {
	c.mu.Lock()
	pending, ok := c.interactions[id]
	if ok && pending.sessionID == sessionID {
		delete(c.interactions, id)
	} else {
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return fmt.Errorf("user interaction %q is no longer pending in this session", id)
	}
	pending.response <- userInteractionResult{Response: append(json.RawMessage(nil), response...)}
	return nil
}
