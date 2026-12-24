package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/modelruntime"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (c *Core) loadSteeringInputs(ctx context.Context, sessionID, parentExecutionID string, finalizing bool) ([]agentloop.SteeringInput, error) {
	if c == nil || ctx == nil || sessionID == "" || parentExecutionID == "" {
		return nil, errors.New("core, context, session id, and parent execution id are required")
	}
	c.queue.mutation.Lock()
	defer c.queue.mutation.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	activeParent, hasMemoryParent := c.tasks.steering[sessionID]
	if hasMemoryParent && activeParent != parentExecutionID {
		return nil, nil
	}
	if !hasMemoryParent {
		if x := c.tasks.executions[parentExecutionID]; x != nil && x.finishing {
			return nil, nil
		}
		activeTurn, found, turnErr := c.sessions.QueuedTurnByExecutionID(ctx, sessionID, parentExecutionID)
		if turnErr != nil {
			return nil, fmt.Errorf("inspect parent queued turn: %w", turnErr)
		}
		if !found || activeTurn.Status != storage.QueuedTurnActive {
			return nil, nil
		}
	}
	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list steering inputs: %w", err)
	}
	inputs := make([]agentloop.SteeringInput, 0)
	for _, item := range queued {
		if item.Status != storage.QueuedTurnQueued {
			continue
		}
		request, err := decodeStoredTurnRequest(item.Request)
		if err != nil {
			return nil, fmt.Errorf("decode steering input %s: %w", item.ExecutionID, err)
		}
		if !request.SteerInput || request.SteerParentExecutionID != parentExecutionID {
			continue
		}
		input, err := modelruntime.NewResponseInput(request.Input)
		if err != nil {
			return nil, fmt.Errorf("decode steering input %s payload: %w", item.ExecutionID, err)
		}
		inputs = append(inputs, agentloop.SteeringInput{QueueID: item.QueueID, ExecutionID: item.ExecutionID, Input: *input})
	}
	if finalizing && len(inputs) == 0 {
		delete(c.tasks.steering, sessionID)
	}
	return inputs, nil
}

func (c *Core) acknowledgeSteeringInputs(ctx context.Context, sessionID, parentExecutionID string, inputs []agentloop.SteeringInput) ([]agentloop.SteeringInput, error) {
	if c == nil || ctx == nil || sessionID == "" || parentExecutionID == "" {
		return nil, errors.New("core, context, session id, and parent execution id are required")
	}
	c.queue.mutation.Lock()
	defer c.queue.mutation.Unlock()
	parent, found, err := c.sessions.QueuedTurnByExecutionID(ctx, sessionID, parentExecutionID)
	if err != nil {
		return nil, err
	}
	if !found || parent.Status != storage.QueuedTurnActive {
		return nil, errors.New("steering parent is not active")
	}
	active, err := decodeStoredTurnRequest(parent.Request)
	if err != nil {
		return nil, err
	}
	accepted := make([]agentloop.SteeringInput, 0, len(inputs))
	for _, input := range inputs {
		queued, found, err := c.sessions.QueuedTurnByExecutionID(ctx, sessionID, input.ExecutionID)
		if err != nil {
			return accepted, err
		}
		if !found {
			// A checkpoint can predate the receipt. Replay the version actually
			// accepted, including any edits made after the loop loaded it.
			for _, saved := range active.Injected {
				if saved.ExecutionID == input.ExecutionID {
					accepted = append(accepted, saved)
					break
				}
			}
			continue
		}
		if queued.Status != storage.QueuedTurnQueued || queued.QueueID != input.QueueID {
			continue
		}
		request, err := decodeStoredTurnRequest(queued.Request)
		if err != nil {
			return accepted, err
		}
		if !request.SteerInput || request.SteerParentExecutionID != parentExecutionID {
			continue
		}
		latest, err := modelruntime.NewResponseInput(request.Input)
		if err != nil {
			return accepted, err
		}
		input.Input = *latest
		active.Injected = append(active.Injected, input)
		updated, err := json.Marshal(active)
		if err != nil {
			return accepted, err
		}
		event := Event{
			Kind: EventTaskInputInjected, SessionID: sessionID, QueueID: input.QueueID,
			ExecutionID: parentExecutionID, InputExecutionID: input.ExecutionID, Status: TaskCompleted,
		}
		if err := c.sessions.InjectQueuedTurn(ctx, parent, queued, updated, mustMarshalEvent(event)); err != nil {
			return accepted, fmt.Errorf("acknowledge steering input %s: %w", input.ExecutionID, err)
		}
		parent.Request = updated
		c.resolveTurnWaiter(input.ExecutionID, turnResult{})
		accepted = append(accepted, input)
		c.eventHub(sessionID).notifyDurable()
	}
	return accepted, nil
}
