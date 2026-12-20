package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/storage"
	publicmodel "github.com/afterlune/lune/core/model"
)

// ExternalWaitInfo describes a durable tool suspension awaiting an external
// webhook, async job result, or host-scheduled timer wakeup.
type ExternalWaitInfo struct {
	ID           string          `json:"id"`
	WaitID       string          `json:"waitId"`
	RunID        string          `json:"runId,omitempty"`
	InvocationID string          `json:"invocationId,omitempty"`
	ExecutionID  string          `json:"executionId"`
	CallID       string          `json:"callId"`
	AgentID      string          `json:"agentId,omitempty"`
	Tool         string          `json:"tool"`
	Kind         string          `json:"kind,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	ResumeAt     *time.Time      `json:"resumeAt,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	PauseTurn    bool            `json:"pauseTurn,omitempty"`
}

// ExternalWaitResult supplies the final outcome for a suspended external wait.
type ExternalWaitResult struct {
	Output      string                  `json:"output,omitempty"`
	ModelOutput *publicmodel.ToolOutput `json:"modelOutput,omitempty"`
	Err         string                  `json:"error,omitempty"`
}

func externalWaitInfoFromPending(item agentruntime.PendingExternalWait) ExternalWaitInfo {
	var resumeAtCopy *time.Time
	if item.Wait.ResumeAt != nil {
		ts := item.Wait.ResumeAt.UTC()
		resumeAtCopy = &ts
	}
	var metadataCopy json.RawMessage
	if len(item.Wait.Metadata) > 0 {
		metadataCopy = append(json.RawMessage(nil), item.Wait.Metadata...)
	}
	return ExternalWaitInfo{
		ID:           item.ID,
		WaitID:       item.Wait.WaitID,
		RunID:        item.RunID,
		InvocationID: item.InvocationID,
		ExecutionID:  item.ExecutionID,
		CallID:       item.CallID,
		AgentID:      item.Wait.AgentID,
		Tool:         item.Wait.Tool,
		Kind:         item.Wait.Kind,
		Reason:       item.Wait.Reason,
		ResumeAt:     resumeAtCopy,
		Metadata:     metadataCopy,
		PauseTurn:    item.Wait.PauseTurn,
	}
}

func cloneExternalWaitInfo(info ExternalWaitInfo) ExternalWaitInfo {
	if info.ResumeAt != nil {
		ts := info.ResumeAt.UTC()
		info.ResumeAt = &ts
	}
	if len(info.Metadata) > 0 {
		info.Metadata = append(json.RawMessage(nil), info.Metadata...)
	}
	return info
}

func convertExternalWaitModelOutput(src *publicmodel.ToolOutput) (*model.ToolOutput, error) {
	if src == nil {
		return nil, nil
	}
	data, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("encode external wait model output: %w", err)
	}
	var converted model.ToolOutput
	if err := json.Unmarshal(data, &converted); err != nil {
		return nil, fmt.Errorf("decode external wait model output: %w", err)
	}
	return &converted, nil
}

// PendingExternalWaits returns all durable external wait suspensions for sessionID.
func (c *Core) PendingExternalWaits(ctx context.Context, sessionID string) ([]ExternalWaitInfo, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("core, context, and session id are required")
	}
	waits, err := c.runtime.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]ExternalWaitInfo, 0, len(waits))
	for _, item := range waits {
		out = append(out, externalWaitInfoFromPending(item))
	}
	return out, nil
}

// PendingExternalWaits returns all durable external wait suspensions for this session.
func (r *SessionRuntime) PendingExternalWaits(ctx context.Context) ([]ExternalWaitInfo, error) {
	if r == nil || r.core == nil || ctx == nil {
		return nil, errors.New("session runtime and context are required")
	}
	return r.core.PendingExternalWaits(ctx, r.sessionID)
}

// CompleteExternalWait records the completion payload for a suspended external wait
// and schedules resumption of the owning storage.
func (c *Core) CompleteExternalWait(ctx context.Context, sessionID, waitID string, result ExternalWaitResult) error {
	return c.completeExternalWait(ctx, sessionID, waitID, "", result, false)
}

// CompleteExternalWaitWithPermissionLimit records the completion payload for a
// suspended external wait and resumes recovery within permissionLimit.
func (c *Core) CompleteExternalWaitWithPermissionLimit(ctx context.Context, sessionID, waitID string, result ExternalWaitResult, permissionLimit PermissionMode) error {
	if permissionLimit != "" {
		if err := c.validatePermissionOverride(string(permissionLimit)); err != nil {
			return err
		}
	}
	return c.completeExternalWait(ctx, sessionID, waitID, "", result, true, permissionLimit)
}

func (c *Core) completeExternalWait(ctx context.Context, sessionID, waitID, expectedExecutionID string, result ExternalWaitResult, recoverNow bool, permissionLimitOpt ...PermissionMode) error {
	if c == nil || ctx == nil || sessionID == "" || waitID == "" {
		return errors.New("core, context, session id, and wait id are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var permissionLimit PermissionMode
	if len(permissionLimitOpt) > 0 {
		permissionLimit = permissionLimitOpt[0]
	}
	waits, err := c.runtime.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("inspect pending external waits: %w", err)
	}
	var target agentruntime.PendingExternalWait
	var found bool
	for _, candidate := range waits {
		if candidate.ID == waitID || candidate.Wait.WaitID == waitID || candidate.CallID == waitID {
			target = candidate
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("external wait %q is no longer pending in this session", waitID)
	}
	if expectedExecutionID != "" && target.ExecutionID != expectedExecutionID {
		return fmt.Errorf("external wait %q belongs to a stale execution", waitID)
	}
	convertedOutput, err := convertExternalWaitModelOutput(result.ModelOutput)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(agentgraph.ExternalWaitResponse{
		WaitID:      target.ID,
		Output:      result.Output,
		ModelOutput: convertedOutput,
		Err:         result.Err,
	})
	if err != nil {
		return err
	}
	input := storage.GraphResumeInput{
		RunID:        target.RunID,
		InvocationID: target.InvocationID,
		CallID:       target.CallID,
		Payload:      payload,
	}
	leaseCtx := c.withSessionLeaseContext(ctx, sessionID)
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return errors.New("core is closed")
	}
	state, known := c.activeTasks[sessionID]
	if known && state.Status == TaskRunning && state.ExecutionID != target.ExecutionID {
		c.mu.Unlock()
		return fmt.Errorf("external wait %q is no longer pending in this session", waitID)
	}
	admittedRunDone := c.executionRuns[target.ExecutionID]
	inserted, err := c.sessions.PutGraphResumeInput(leaseCtx, sessionID, input)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if !inserted {
		return fmt.Errorf("external wait %q has already been resolved", waitID)
	}
	if recoverNow {
		if admittedRunDone != nil {
			select {
			case <-admittedRunDone:
			case <-ctx.Done():
				return ctx.Err()
			}
			nextWaits, inspectErr := c.runtime.PendingExternalWaits(ctx, sessionID)
			if inspectErr != nil {
				return inspectErr
			}
			stillWaiting := false
			for _, w := range nextWaits {
				if w.RunID == target.RunID && w.InvocationID == target.InvocationID && w.CallID == target.CallID && w.ExecutionID == target.ExecutionID {
					stillWaiting = true
					break
				}
			}
			if !stillWaiting {
				return nil
			}
		}
		if _, _, err := c.recoverSessionWithPermissionLimit(c.withSessionLeaseContext(ctx, sessionID), sessionID, false, permissionLimit); err != nil {
			if errors.Is(err, ErrSessionBusy) {
				return nil
			}
			return fmt.Errorf("resume external wait: %w", err)
		}
		return nil
	}
	if c.controlChannel != nil {
		if pubErr := c.controlChannel.PublishControl(ctx, storage.ControlSignal{
			Kind:      storage.ControlWakeQueue,
			SessionID: sessionID,
		}); pubErr != nil {
			c.logger.Warn("publish external wait queue wakeup", "session_id", sessionID, "wait_id", waitID, "error", pubErr)
		}
	}
	c.scheduleQueueDrain(sessionID)
	return nil
}

// CompleteExternalWait records the completion payload for a suspended external wait
// in this session and schedules recovery of the paused turn.
func (r *SessionRuntime) CompleteExternalWait(ctx context.Context, waitID string, result ExternalWaitResult) error {
	if r == nil || r.core == nil || ctx == nil || waitID == "" {
		return errors.New("session runtime, context, and wait id are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.core.CompleteExternalWait(ctx, r.sessionID, waitID, result)
}

// CompleteExternalWaitWithPermissionLimit records the completion payload for a
// suspended external wait in this session and resumes recovery within limit.
func (r *SessionRuntime) CompleteExternalWaitWithPermissionLimit(ctx context.Context, waitID string, result ExternalWaitResult, permissionLimit PermissionMode) error {
	if r == nil || r.core == nil || ctx == nil || waitID == "" {
		return errors.New("session runtime, context, and wait id are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.core.CompleteExternalWaitWithPermissionLimit(ctx, r.sessionID, waitID, result, permissionLimit)
}
