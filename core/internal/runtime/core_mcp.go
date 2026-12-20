package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/storage"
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

func (c *Core) resolveUserQuestion(ctx context.Context, sessionID string, answer UserQuestionAnswer, permissionLimit PermissionMode) error {
	if c == nil || ctx == nil || sessionID == "" || answer.ExecutionID == "" || answer.RunID == "" || answer.InvocationID == "" || answer.CallID == "" {
		return errors.New("session runtime and exact user question wait identity are required")
	}
	if permissionLimit != "" {
		if err := c.validatePermissionOverride(string(permissionLimit)); err != nil {
			return err
		}
	}
	question, pending, err := c.runtime.PendingUserQuestion(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("inspect pending user question: %w", err)
	}
	input := storage.GraphResumeInput{RunID: answer.RunID, InvocationID: answer.InvocationID, CallID: answer.CallID}
	if pending && question.ExecutionID == answer.ExecutionID && question.RunID == answer.RunID && question.InvocationID == answer.InvocationID && question.CallID == answer.CallID {
		if err := validateQuestionAnswers(question.Questions, answer.Answers); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(answer.Answers)
	if err != nil {
		return err
	}
	input.Payload = payload
	// Serialize receipt admission with task startup. A graph run ID is reused
	// by later turns, so the execution ID is part of the host wait identity.
	ctx = c.withSessionLeaseContext(ctx, sessionID)
	c.mu.Lock()
	state, known := c.activeTasks[sessionID]
	if pending && question.ExecutionID != answer.ExecutionID || known && state.ExecutionID != answer.ExecutionID {
		c.mu.Unlock()
		return errors.New("user question belongs to a stale execution")
	}
	inserted, err := c.sessions.PutGraphResumeInput(ctx, sessionID, input)
	admittedRunDone := c.executionRuns[question.ExecutionID]
	c.mu.Unlock()
	if err != nil {
		return err
	}
	matches := pending && question.ExecutionID == answer.ExecutionID && question.RunID == answer.RunID && question.InvocationID == answer.InvocationID && question.CallID == answer.CallID
	if matches {
		if err := c.sessions.DeleteUserQuestionDraft(ctx, sessionID, answer.RunID, answer.InvocationID, answer.CallID); err != nil {
			return err
		}
	}
	if !matches {
		if inserted {
			_ = c.sessions.DeleteGraphResumeInput(ctx, sessionID, input)
			return fmt.Errorf("user question %q is stale or no longer pending in this session", answer.CallID)
		}
		return nil
	}
	if admittedRunDone != nil {
		// Wait for this attempt's pause commit, not a later resumed attempt.
		select {
		case <-admittedRunDone:
		case <-ctx.Done():
			return ctx.Err()
		}
		next, waiting, inspectErr := c.runtime.PendingUserQuestion(ctx, sessionID)
		if inspectErr != nil {
			return inspectErr
		}
		if !waiting || next.RunID != question.RunID || next.InvocationID != question.InvocationID || next.CallID != question.CallID || next.ExecutionID != question.ExecutionID {
			return nil
		}
	}

	if _, _, err := c.recoverSessionWithPermissionLimit(ctx, sessionID, false, permissionLimit); err != nil {
		if errors.Is(err, ErrSessionBusy) {
			return nil
		}
		return fmt.Errorf("resume answered user question: %w", err)
	}
	return nil
}
