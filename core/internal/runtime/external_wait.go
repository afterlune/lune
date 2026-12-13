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
	"github.com/afterlune/lune/core/internal/session"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
)

// ExternalWaitInfo describes a durable tool suspension awaiting an external
// webhook, async job result, or host-scheduled timer wakeup.
type ExternalWaitInfo struct {
	ID          string          `json:"id"`
	WaitID      string          `json:"waitId"`
	ExecutionID string          `json:"executionId"`
	CallID      string          `json:"callId"`
	AgentID     string          `json:"agentId,omitempty"`
	Tool        string          `json:"tool"`
	Kind        string          `json:"kind,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	ResumeAt    *time.Time      `json:"resumeAt,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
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
		ID:          item.ID,
		WaitID:      item.Wait.WaitID,
		ExecutionID: item.ExecutionID,
		CallID:      item.CallID,
		AgentID:     item.Wait.AgentID,
		Tool:        item.Wait.Tool,
		Kind:        item.Wait.Kind,
		Reason:      item.Wait.Reason,
		ResumeAt:    resumeAtCopy,
		Metadata:    metadataCopy,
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

// CompleteExternalWait records the completion payload for a suspended external wait
// and schedules resumption of the owning session.
func (c *Core) CompleteExternalWait(ctx context.Context, sessionID, waitID string, result ExternalWaitResult) error {
	if c == nil || ctx == nil || sessionID == "" || waitID == "" {
		return errors.New("core, context, session id, and wait id are required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	waits, err := c.runtime.PendingExternalWaits(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("inspect pending external waits: %w", err)
	}
	var target agentruntime.PendingExternalWait
	var found bool
	for _, candidate := range waits {
		if candidate.ID == waitID || candidate.Wait.WaitID == waitID {
			target = candidate
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("external wait %q is no longer pending in this session", waitID)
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
	input := session.GraphResumeInput{
		RunID:        target.RunID,
		InvocationID: target.InvocationID,
		CallID:       target.CallID,
		Payload:      payload,
	}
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
	c.mu.Unlock()

	if _, err := c.sessions.PutGraphResumeInput(c.withSessionLeaseContext(ctx, sessionID), sessionID, input); err != nil {
		return err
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
