package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// ExternalWaitInfo describes a durable tool suspension awaiting an external
// webhook, async job result, or host-scheduled timer wakeup.
type ExternalWaitInfo struct {
	// Tool identity is separate from the checkpoint reply address below.
	ToolInvocationID string `json:"toolInvocationId,omitempty"`
	ToolCallID       string `json:"toolCallId,omitempty"`
	// ID addresses this suspension. WaitID is the tool's correlation key
	// and can be reused by different calls.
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

func externalWaitInfoFromPending(item storedExternalWait) ExternalWaitInfo {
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
		ID: item.ID, ToolInvocationID: item.Wait.ToolInvocationID, ToolCallID: item.Wait.CallID,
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

func convertExternalWaitModelOutput(src *publicmodel.ToolOutput) (*publicmodel.ToolOutput, error) {
	if src == nil {
		return nil, nil
	}
	data, err := json.Marshal(src)
	if err != nil {
		return nil, fmt.Errorf("encode external wait model output: %w", err)
	}
	var converted publicmodel.ToolOutput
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
	waits, err := c.checkpoints.PendingExternalWaits(ctx, sessionID)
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
// and schedules resumption of the owning session. Pass ExternalWaitInfo.ID.
func (c *Core) CompleteExternalWait(ctx context.Context, sessionID, waitID string, result ExternalWaitResult) error {
	return c.completeExternalWait(ctx, sessionID, waitID, result, "")
}

// CompleteExternalWaitWithPermissionLimit records the completion payload for a
// suspended external wait and resumes recovery within permissionLimit.
func (c *Core) CompleteExternalWaitWithPermissionLimit(ctx context.Context, sessionID, waitID string, result ExternalWaitResult, permissionLimit PermissionMode) error {
	if permissionLimit != "" {
		if err := c.validatePermissionOverride(string(permissionLimit)); err != nil {
			return err
		}
	}
	return c.completeExternalWait(ctx, sessionID, waitID, result, permissionLimit)
}

func (c *Core) completeExternalWait(ctx context.Context, sessionID, waitID string, result ExternalWaitResult, limit PermissionMode) error {
	if waitID == "" {
		return errors.New("wait id is required")
	}
	converted, err := convertExternalWaitModelOutput(result.ModelOutput)
	if err != nil {
		return err
	}
	_, _, err = c.recoverSession(ctx, sessionID, recoveryOptions{limit: limit, answer: func(cp checkpointSummary, _ PermissionMode, a *storage.ResumeAdmission) error {
		for _, target := range checkpointWaits(cp) {
			if target.ID != waitID {
				continue
			}
			var evidence json.RawMessage
			if target.Wait.Kind == publictool.DeviceReceiptKind {
				if result.Err != "" || result.ModelOutput != nil || result.Output == "" || len(result.Output) > publictool.OutputMaxBytes {
					return errors.New("a signed device receipt is required")
				}
				w := target.Wait
				row, err := c.invocations.GetToolInvocationForSession(ctx, sessionID, w.ToolInvocationID)
				if err != nil || row.Status != storage.ToolInvocationWaiting || row.SessionID != sessionID || row.ExecutionID != target.ExecutionID || row.RunID != target.RunID || row.InvocationID != w.ToolInvocationID || row.CallID != w.CallID || row.Name != w.Tool {
					return errors.New("device invocation no longer matches")
				}
				verified, err := c.registry.VerifyDeviceReceipt(recoveryContext(ctx, row), row.Name, row.Arguments, row.TargetFingerprint, w.WaitID, w.Metadata, result.Output)
				if err != nil {
					return err
				}
				evidence = json.RawMessage(result.Output)
				result.Output = verified
			}
			key := target.Wait.WaitID
			if key == "" {
				key = target.CallID
			}
			payload, err := json.Marshal(agentloop.ExternalWaitResponse{WaitID: key, Output: result.Output, ModelOutput: converted, Err: result.Err, DeviceReceipt: evidence})
			if err != nil {
				return err
			}
			a.Reply = &storage.ResumeInput{RunID: target.RunID, InvocationID: target.InvocationID, CallID: target.CallID, Payload: payload}
			return nil
		}
		return fmt.Errorf("external wait %q is no longer pending in this session", waitID)
	}})
	return err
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
