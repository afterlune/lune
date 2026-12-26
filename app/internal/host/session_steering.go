package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

// Steering carries only the input into an existing execution. It must not
// silently discard the sender's authority, service identity or limits.
func (c *Core) canSteer(parent, child storedTurnRequest) bool {
	if parent.ModelBinding == "" || parent.ModelBinding != child.ModelBinding || parent.Settings.ModelProfile != child.Settings.ModelProfile ||
		child.NoInteractiveDecisions && !parent.NoInteractiveDecisions || parent.Execution != child.Execution || parent.MaxToolRounds != child.MaxToolRounds ||
		child.EnforceBudget && !parent.EnforceBudget || child.ResponseText != nil && !reflect.DeepEqual(child.ResponseText, parent.ResponseText) {
		return false
	}
	for key, value := range child.Extensions {
		if !bytes.Equal(value, parent.Extensions[key]) {
			return false
		}
	}
	effective, err := c.restrictPermissions("", parent.PermissionOverride, parent.PermissionLimit)
	if err != nil || effective == "" || child.PermissionOverride == "" {
		return false
	}
	restricted, err := c.restrictPermissions(effective, child.PermissionOverride, child.PermissionLimit)
	return err == nil && restricted == effective
}

// The inbox holds the claim stable until the queue mutation.
func (c *Core) steeringTarget(ctx context.Context, sessionID string, child storedTurnRequest) (string, error) {
	rows, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Status != storage.QueuedTurnActive {
			continue
		}
		c.mu.RLock()
		current, _ := c.tasks.steeringParent(sessionID)
		closed := c.tasks.byID[sessionID].finishing(row.ExecutionID) || (c.tasks.running(sessionID) && current != row.ExecutionID)
		c.mu.RUnlock()
		if closed {
			return "", nil
		}
		parent, err := decodeStoredTurnRequest(row.Request)
		if err != nil {
			return "", err
		}
		if c.canSteer(parent, child) {
			return row.ExecutionID, nil
		}
	}
	return "", nil
}

func (c *Core) loadSteeringInputs(ctx context.Context, sessionID, parentExecutionID string, finalizing bool) ([]agentloop.SteeringInput, error) {
	if c == nil || ctx == nil || sessionID == "" || parentExecutionID == "" {
		return nil, errors.New("core, context, session id, and parent execution id are required")
	}
	leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
	if lockErr != nil {
		return nil, lockErr
	}
	defer leave()
	c.mu.RLock()
	activeParent, hasMemoryParent := c.tasks.steeringParent(sessionID)
	finishing := c.tasks.byID[sessionID].finishing(parentExecutionID)
	c.mu.RUnlock()
	if hasMemoryParent && activeParent != parentExecutionID {
		return nil, nil
	}
	if finishing {
		return nil, nil
	}
	queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list steering inputs: %w", err)
	}
	var active storedTurnRequest
	for _, row := range queued {
		if row.Status == storage.QueuedTurnActive && row.ExecutionID == parentExecutionID {
			active, err = decodeStoredTurnRequest(row.Request)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	if active.ModelBinding == "" {
		return nil, nil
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
		if request.SteerParentExecutionID != parentExecutionID || !c.canSteer(active, request) {
			continue
		}
		input, err := modelruntime.NewResponseInput(request.Input)
		if err != nil {
			return nil, fmt.Errorf("decode steering input %s payload: %w", item.ExecutionID, err)
		}
		inputs = append(inputs, agentloop.SteeringInput{QueueID: item.QueueID, ExecutionID: item.ExecutionID, Input: *input})
	}
	if finalizing && len(inputs) == 0 {
		c.mu.Lock()
		c.tasks.stopSteering(sessionID)
		c.mu.Unlock()
	}
	return inputs, nil
}

func (c *Core) acknowledgeSteeringInputs(ctx context.Context, sessionID, parentExecutionID string, inputs []agentloop.SteeringInput) ([]agentloop.SteeringInput, error) {
	if c == nil || ctx == nil || sessionID == "" || parentExecutionID == "" {
		return nil, errors.New("core, context, session id, and parent execution id are required")
	}
	leave, lockErr := c.queue.inboxes.enter(ctx, sessionID)
	if lockErr != nil {
		return nil, lockErr
	}
	defer leave()
	parent, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, parentExecutionID)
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
		queued, found, err := c.queue.store.QueuedTurnByExecutionID(ctx, sessionID, input.ExecutionID)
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
		if request.SteerParentExecutionID != parentExecutionID || !c.canSteer(active, request) {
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
		if err := c.queue.store.InjectQueuedTurn(ctx, parent, queued, updated, mustMarshalEvent(event)); err != nil {
			return accepted, fmt.Errorf("acknowledge steering input %s: %w", input.ExecutionID, err)
		}
		parent.Request = updated
		c.resolveTurnWaiter(sessionID, input.ExecutionID, nil)
		accepted = append(accepted, input)
		c.eventHub(sessionID).notifyDurable()
	}
	return accepted, nil
}
