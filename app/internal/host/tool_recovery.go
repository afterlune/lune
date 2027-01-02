package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

var errToolNotStarted = errors.New("tool admission failed")

// ErrToolRecoveryRetryNotAllowed is returned when a host tries to retry an
// unknown invocation without matching retryable admission evidence.
var ErrToolRecoveryRetryNotAllowed = errors.New("tool recovery retry is not allowed")

func encodeToolCallOutput(output model.InputFunctionCallOutput) (json.RawMessage, error) {
	return json.Marshal(agentloop.ReceiptFromOutput(output))
}

func decodeStoredToolCall(data json.RawMessage) (model.InputFunctionCallOutput, *publictool.SuspendError, error) {
	var stored agentloop.ToolReceipt
	if err := json.Unmarshal(data, &stored); err != nil {
		return model.InputFunctionCallOutput{}, nil, err
	}
	return stored.Result(), stored.Suspend, nil
}

func toolIntent(identity publictool.CallIdentity, call model.OutputFunctionCall) storage.ToolInvocation {
	arguments := json.RawMessage(call.Arguments)
	if !json.Valid(arguments) {
		arguments = json.RawMessage("null")
	}
	return storage.ToolInvocation{
		RunID: identity.RunID, InvocationID: identity.InvocationID, SessionID: identity.SessionID,
		ExecutionID: identity.ExecutionID, AgentID: identity.AgentID, CallID: call.CallID, Name: call.Name, Arguments: arguments,
	}
}

// Look up a persisted outcome without calling or reauthorizing the tool.
// A suspended invocation resumes through the normal external wait path.
func (c *Core) settledOutput(ctx context.Context, call model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error) {
	var zero model.InputFunctionCallOutput
	intent := toolIntent(publictool.CallIdentityFromContext(ctx), call)
	row, err := c.invocations.GetToolInvocationForSession(ctx, intent.SessionID, intent.InvocationID)
	if errors.Is(err, storage.ErrNotFound) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	if !row.Matches(intent) {
		return zero, false, storage.ErrCheckpointConflict
	}
	switch row.Status {
	case storage.ToolInvocationRetry:
		if !c.canRetryToolInvocation(ctx, row) {
			return zero, false, c.rejectRetry(ctx, row)
		}
		return zero, false, nil
	case storage.ToolInvocationWaiting, storage.ToolInvocationCompleted, storage.ToolInvocationResolved, storage.ToolInvocationSkipped:
		output, err := c.replayToolCall(ctx, row)
		return output, err == nil, err
	case storage.ToolInvocationRunning:
		if out, found, err := c.lookupInvocation(ctx, row); err != nil || found {
			if err != nil {
				return zero, false, err
			}
			event := finishEvent(ctx, row, out.Outcome, true)
			if err := c.commitToolResult(ctx, row, out, nil, nil, event); err != nil {
				return zero, false, err
			}
			return out, true, nil
		}
		if link, err := c.runningChild(ctx, row); err != nil || link != nil {
			// Delegation resumes the linked child under the original invocation.
			return zero, false, err
		}
		return zero, false, &ToolRecoveryRequiredError{InvocationID: intent.InvocationID}
	default:
		return zero, false, &ToolRecoveryRequiredError{InvocationID: intent.InvocationID}
	}
}

func (c *Core) replayToolCall(ctx context.Context, row storage.ToolInvocation) (model.InputFunctionCallOutput, error) {
	output, wait, err := decodeStoredToolCall(row.Output)
	if err != nil {
		return model.InputFunctionCallOutput{}, fmt.Errorf("decode saved tool invocation result: %w", err)
	}
	if output.CallID != row.CallID {
		return model.InputFunctionCallOutput{}, storage.ErrCheckpointConflict
	}
	if wait != nil {
		return model.InputFunctionCallOutput{}, wait
	}
	return output, nil
}

func recoveryContext(ctx context.Context, row storage.ToolInvocation) context.Context {
	return publictool.WithCallIdentity(ctx, publictool.CallIdentity{
		RunID: row.RunID, SessionID: row.SessionID, ExecutionID: row.ExecutionID,
		AgentID: row.AgentID, InvocationID: row.InvocationID, PermissionMode: publictool.PermissionModeFromContext(ctx),
	})
}

func retryMatches(row storage.ToolInvocation, binding tool.ExecutionBinding) bool {
	return row.RetryAllowed && binding.RetryAllowed && row.TargetFingerprint != "" && row.TargetFingerprint == binding.Fingerprint
}

func (c *Core) canRetryToolInvocation(ctx context.Context, row storage.ToolInvocation) bool {
	return row.RetryAllowed && retryMatches(row, c.registry.RecoveryBinding(recoveryContext(ctx, row), row.Name, row.Arguments))
}

// Reopen the original unknown outcome even when its target disappears
// between the recovery decision and authorization of the retry.
func (c *Core) rejectRetry(ctx context.Context, record storage.ToolInvocation) error {
	if err := c.invocations.MarkToolInvocationUnknown(ctx, record.RunID, record.InvocationID); err != nil {
		return err
	}
	record.Status = storage.ToolInvocationUnknown
	c.emitToolRecoveryRequired(ctx, publictool.CallIdentityFromContext(ctx), record)
	return errors.Join(ErrToolRecoveryRetryNotAllowed, &ToolRecoveryRequiredError{InvocationID: record.InvocationID})
}

func withToolAttemptIdentity(ctx context.Context, identity publictool.CallIdentity, idempotencyKey string) (context.Context, error) {
	attemptID, err := newID()
	if err != nil {
		return nil, fmt.Errorf("generate tool attempt id: %w", err)
	}
	execIdentity := identity
	execIdentity.AttemptID = attemptID
	execIdentity.IdempotencyKey = idempotencyKey
	return publictool.WithCallIdentity(ctx, execIdentity), nil
}

func (c *Core) executeToolCall(ctx context.Context, call model.OutputFunctionCall, binding tool.ExecutionBinding, execute tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
	identity := publictool.CallIdentityFromContext(ctx)
	if binding.Delegates {
		ctx = context.WithValue(ctx, delegateKey{}, identity)
	}
	if identity.SessionID == "" || identity.RunID == "" || identity.InvocationID == "" {
		return execute(ctx)
	}
	intent := toolIntent(identity, call)
	intent.TargetFingerprint, intent.RetryAllowed = binding.Fingerprint, binding.RetryAllowed
	record, created, err := c.invocations.StartToolInvocation(ctx, intent)
	if err != nil {
		return model.InputFunctionCallOutput{}, fmt.Errorf("%w: %w: %w", errToolNotStarted, ErrToolInvocationPersistence, err)
	}
	run := func(attemptCtx context.Context) (model.InputFunctionCallOutput, error) {
		out, err := c.runAndSaveToolCall(attemptCtx, record, execute)
		if !errors.Is(err, publictool.ErrOutcomeUnknown) {
			return out, err
		}
		if err := c.invocations.MarkToolInvocationUnknown(context.WithoutCancel(ctx), record.RunID, record.InvocationID); err != nil {
			return out, fmt.Errorf("%w: %w", ErrToolInvocationPersistence, err)
		}
		c.emitToolRecoveryRequired(ctx, identity, record)
		return out, &ToolRecoveryRequiredError{InvocationID: record.InvocationID}
	}
	if created {
		attemptCtx, err := withToolAttemptIdentity(ctx, identity, record.InvocationID)
		if err != nil {
			return model.InputFunctionCallOutput{}, err
		}
		return run(attemptCtx)
	}
	switch record.Status {
	case storage.ToolInvocationWaiting, storage.ToolInvocationCompleted, storage.ToolInvocationSkipped, storage.ToolInvocationResolved:
		return c.replayToolCall(ctx, record)
	case storage.ToolInvocationRetry:
		if !retryMatches(record, binding) {
			// The group may have changed since the user selected retry.
			// Compare the selected implementation, not a new registry lookup.
			return model.InputFunctionCallOutput{}, c.rejectRetry(ctx, record)
		}
		if err := c.invocations.ClaimToolInvocationRetry(ctx, record.RunID, record.InvocationID); err != nil {
			return model.InputFunctionCallOutput{}, err
		}
		attemptCtx, err := withToolAttemptIdentity(ctx, identity, record.InvocationID)
		if err != nil {
			return model.InputFunctionCallOutput{}, err
		}
		return run(attemptCtx)
	case storage.ToolInvocationRunning:
		if link, err := c.runningChild(ctx, record); err != nil {
			return model.InputFunctionCallOutput{}, err
		} else if link != nil && binding.Delegates && binding.Fingerprint == record.TargetFingerprint {
			attemptCtx, err := withToolAttemptIdentity(ctx, identity, record.InvocationID)
			if err != nil {
				return model.InputFunctionCallOutput{}, err
			}
			return run(attemptCtx)
		}
		if err := c.invocations.MarkToolInvocationUnknown(ctx, record.RunID, record.InvocationID); err != nil {
			return model.InputFunctionCallOutput{}, err
		}
		record.Status = storage.ToolInvocationUnknown
		c.emitToolRecoveryRequired(ctx, identity, record)
		return model.InputFunctionCallOutput{}, &ToolRecoveryRequiredError{InvocationID: record.InvocationID}
	case storage.ToolInvocationUnknown:
		c.emitToolRecoveryRequired(ctx, identity, record)
		return model.InputFunctionCallOutput{}, &ToolRecoveryRequiredError{InvocationID: record.InvocationID}
	default:
		return model.InputFunctionCallOutput{}, fmt.Errorf("tool invocation %q has unsupported state %q", record.InvocationID, record.Status)
	}
}

// The registry observer supplies transient details synchronously. Buffer
// them only for this invocation until the durable outcome has committed.
type toolFinishKey struct{}

func finishEvent(ctx context.Context, row storage.ToolInvocation, outcome model.ToolOutcome, recovered bool) Event {
	return Event{Kind: EventToolFinished, SessionID: row.SessionID, TaskID: publictool.CallIdentityFromContext(ctx).TaskID, AgentID: row.AgentID, ExecutionID: row.ExecutionID,
		CommandStatus: CommandStatus(outcome.CommandStatus), CommandExitCode: outcome.ExitCode,
		Tool: ToolCall{ID: row.CallID, ExecutionID: row.ExecutionID, InvocationID: row.InvocationID, AgentID: row.AgentID, Name: row.Name, Arguments: row.Arguments, Recovered: recovered, Outcome: outcome.Kind, Failed: outcome.Failed(), Canceled: outcome.Kind == model.OutcomeCancelled, Skipped: outcome.Kind == model.OutcomeSkipped}}
}

func (c *Core) runAndSaveToolCall(ctx context.Context, record storage.ToolInvocation, execute tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
	var write *taskdiff.Write
	if record.Name == "edit_file" || record.Name == "write_file" {
		ctx, write = taskdiff.Capture(ctx, record.InvocationID)
	}
	pending := Event{Tool: ToolCall{InvocationID: record.InvocationID}}
	output, execErr := execute(context.WithValue(ctx, toolFinishKey{}, &pending))
	if write != nil && write.Path == "" {
		write = nil
	}
	var suspend *publictool.SuspendError
	if execErr != nil {
		if !errors.As(execErr, &suspend) {
			return model.InputFunctionCallOutput{}, execErr
		}
		output.CallID = record.CallID
		output.Outcome.Kind = model.OutcomeWaiting
	}
	if output.Outcome.Kind == "" {
		output.Outcome.Kind = model.OutcomeSuccess
	}
	event := finishEvent(ctx, record, output.Outcome, false)
	event.Tool.Duration, event.Tool.Details, event.Tool.AttemptID = pending.Tool.Duration, pending.Tool.Details, pending.Tool.AttemptID
	if err := c.commitToolResult(ctx, record, output, suspend, write, event); err != nil {
		return model.InputFunctionCallOutput{}, err
	}
	if execErr != nil {
		return model.InputFunctionCallOutput{}, execErr
	}
	return output, nil
}

func (c *Core) commitToolResult(ctx context.Context, row storage.ToolInvocation, out model.InputFunctionCallOutput, suspend *publictool.SuspendError, write *taskdiff.Write, event Event) error {
	receipt := agentloop.ReceiptFromOutput(out)
	receipt.Suspend = suspend
	encoded, err := json.Marshal(receipt)
	if err == nil {
		status := storage.ToolInvocationCompleted
		var payload json.RawMessage
		if suspend != nil {
			status = storage.ToolInvocationWaiting
		} else {
			payload = mustMarshalEvent(event)
		}
		err = c.invocations.SaveToolInvocationOutput(context.WithoutCancel(ctx), row.RunID, row.InvocationID, status, encoded, write, payload)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrToolInvocationPersistence, err)
	}
	event.Kind = EventToolDetails
	c.publishLiveEvent(event)
	c.notifyEventHub(row.SessionID)
	return nil
}

func (c *Core) emitToolRecoveryRequired(ctx context.Context, identity publictool.CallIdentity, record storage.ToolInvocation) {
	c.emitWithContext(ctx, Event{
		Kind: EventToolRecoveryRequired, Tool: ToolCall{ID: record.CallID, InvocationID: record.InvocationID, Name: record.Name, Outcome: model.OutcomeUnknown}, SessionID: identity.SessionID, TaskID: identity.TaskID, ExecutionID: identity.ExecutionID,
		AgentID: identity.AgentID, ToolRecovery: &ToolRecoveryRequest{
			InvocationID: record.InvocationID, CallID: record.CallID, AgentID: record.AgentID,
			Tool: record.Name, Arguments: append(json.RawMessage(nil), record.Arguments...),
			RetryAllowed: c.canRetryToolInvocation(ctx, record),
		},
	})
}

// resolveToolRecovery records an explicit recovery choice for a tool call
// whose process may have stopped after causing a side effect.
func (c *Core) resolveToolRecovery(ctx context.Context, sessionID, invocationID string, choice ToolRecoveryResolution) error {
	if c == nil || ctx == nil || sessionID == "" || invocationID == "" {
		return errors.New("core, context, session id, and invocation id are required")
	}
	record, err := c.invocations.GetToolInvocationForSession(ctx, sessionID, invocationID)
	if errors.Is(err, storage.ErrNotFound) {
		requests, lookupErr := c.pendingToolRecoveries(ctx, sessionID)
		if lookupErr != nil {
			return lookupErr
		}
		for _, req := range requests {
			if req.InvocationID == invocationID && req.owner != sessionID {
				return c.withSessionLock(req.owner, func() error {
					return c.resolveToolRecovery(ctx, req.owner, invocationID, choice)
				})
			}
		}
	}
	if err != nil {
		return err
	}
	if record.SessionID != sessionID || record.Status != storage.ToolInvocationUnknown {
		return errors.New("tool invocation is not awaiting recovery in this session")
	}
	resolution := storage.ToolInvocationRetry
	var output, event json.RawMessage
	decision := choice.Decision
	if decision != ToolRecoveryResolve && choice.Output != "" {
		return errors.New("only resolve accepts output")
	}
	if decision == ToolRecoveryResolve || decision == ToolRecoverySkip {
		resolution = storage.ToolInvocationSkipped
		text := "The prior tool outcome is unknown; the host chose to skip retrying this invocation."
		if decision == ToolRecoveryResolve {
			if !utf8.ValidString(choice.Output) || strings.TrimSpace(choice.Output) == "" {
				return errors.New("resolve requires nonempty UTF-8 output")
			}
			resolution = storage.ToolInvocationResolved
			text = "Host-supplied result for an unknown tool outcome: " + choice.Output
		}
		bounded, _ := publictool.BudgetModelToolOutput(ctx, model.NewToolOutputText(text))
		outcome := model.ToolOutcome{Kind: model.OutcomeSkipped}
		if decision == ToolRecoveryResolve {
			outcome.Kind = model.OutcomeResolved
		}
		event = mustMarshalEvent(finishEvent(ctx, record, outcome, true))
		result, encodeErr := encodeToolCallOutput(model.InputFunctionCallOutput{Outcome: outcome,
			CallID: record.CallID, Output: bounded,
		})
		if encodeErr != nil {
			return encodeErr
		}
		output = result
	} else if decision != ToolRecoveryRetry {
		return fmt.Errorf("unknown tool recovery decision %q", decision)
	} else {
		if !c.canRetryToolInvocation(ctx, record) {
			return fmt.Errorf("%w: tool %q changed or is not safe to retry; choose skip or resolve", ErrToolRecoveryRetryNotAllowed, record.Name)
		}
		resolution = storage.ToolInvocationRetry
	}
	if err := c.invocations.ResolveToolInvocation(ctx, sessionID, record.RunID, invocationID, resolution, output, event); err != nil {
		return err
	}
	c.notifyEventHub(sessionID)
	return nil
}

func (c *Core) pendingToolRecoveries(ctx context.Context, sessionID string) ([]ToolRecoveryRequest, error) {
	if c.IsSessionRunning(sessionID) {
		return nil, nil
	}
	pendingState, found, err := c.pendingState(ctx, sessionID)
	if err != nil || !found || pendingState.ExecutionID == "" {
		return nil, err
	}
	return c.executionRecoveries(ctx, sessionID, pendingState.ExecutionID, "", false)
}

// Inspect the entire delegation tree before re-entering any tool. A running
// delegate with a durable link can be joined, but its writes still need an
// explicit decision if their receipts are missing.
func (c *Core) executionRecoveries(ctx context.Context, sessionID, executionID, agentID string, takeover bool) ([]ToolRecoveryRequest, error) {
	invocations, err := c.invocations.PendingToolInvocations(ctx, sessionID, executionID)
	if err != nil {
		return nil, err
	}
	return c.projectRecoveries(ctx, sessionID, agentID, invocations, takeover)
}
func (c *Core) projectRecoveries(ctx context.Context, sessionID, agentID string, invocations []storage.ToolInvocation, takeover bool) ([]ToolRecoveryRequest, error) {
	requests := make([]ToolRecoveryRequest, 0, len(invocations))
	for _, record := range invocations {
		if link, err := c.runningChild(ctx, record); err != nil {
			return nil, err
		} else if link != nil {
			childRequests, err := c.executionRecoveries(ctx, link.SessionID, link.ExecutionID, link.AgentID, takeover)
			if err != nil {
				return nil, err
			}
			requests = append(requests, childRequests...)
			continue
		}
		if record.Status == storage.ToolInvocationRunning {
			_, ok, err := c.lookupInvocation(ctx, record)
			if !takeover && errors.Is(err, publictool.ErrObservationPending) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
		}
		if takeover && record.Status == storage.ToolInvocationRunning {
			if err := c.invocations.MarkToolInvocationUnknown(ctx, record.RunID, record.InvocationID); err != nil {
				return nil, err
			}
		}
		retryAllowed := c.canRetryToolInvocation(ctx, record)
		if agentID != "" {
			record.AgentID = agentID
		}
		requests = append(requests, ToolRecoveryRequest{
			owner:        sessionID,
			InvocationID: record.InvocationID, CallID: record.CallID, AgentID: record.AgentID,
			Tool: record.Name, Arguments: append(json.RawMessage(nil), record.Arguments...),
			RetryAllowed: retryAllowed,
		})
	}
	return requests, nil
}

func (c *Core) checkToolRecovery(ctx context.Context, sessionID string, taskState TaskState) error {
	requests, err := c.executionRecoveries(ctx, sessionID, taskState.ExecutionID, "", true)
	if err != nil || len(requests) == 0 {
		return err
	}
	for i := range requests {
		c.emitWithContext(ctx, Event{Kind: EventToolRecoveryRequired, Tool: ToolCall{ID: requests[i].CallID, InvocationID: requests[i].InvocationID, Name: requests[i].Tool, Outcome: model.OutcomeUnknown}, SessionID: sessionID, TaskID: taskState.TaskID, ExecutionID: taskState.ExecutionID, AgentID: requests[i].AgentID, ToolRecovery: &requests[i]})
	}
	return &ToolRecoveryRequiredError{InvocationID: requests[0].InvocationID}
}

func (c *Core) lookupInvocation(ctx context.Context, row storage.ToolInvocation) (model.InputFunctionCallOutput, bool, error) {
	text, ok, err := c.registry.LookupInvocation(recoveryContext(ctx, row), row.Name, row.Arguments, row.TargetFingerprint)
	if !ok || err != nil {
		return model.InputFunctionCallOutput{}, false, err
	}
	outcome := model.ToolOutcome{Kind: model.OutcomeSuccess}
	if text.Command != nil {
		outcome = text.Command.Outcome(outcome.Kind)
	}
	return model.InputFunctionCallOutput{Outcome: outcome, CallID: row.CallID, Output: model.NewToolOutputText(text.Output)}, true, nil
}

func (c *Core) commitExternalToolReply(ctx context.Context, cp storage.Checkpoint, delta *storage.ConversationDelta, reply storage.ResumeInput, answer agentloop.ToolAnswer) error {
	id, receipt, w := answer.InvocationID, answer.Receipt, answer.Wait
	row, err := c.invocations.GetToolInvocationForSession(ctx, reply.SessionID, id)
	if err != nil {
		return err
	}
	intent := toolIntent(publictool.CallIdentity{SessionID: reply.SessionID, RunID: cp.RunID, ExecutionID: cp.ExecutionID, InvocationID: id, AgentID: w.AgentID}, answer.Call)
	if row.Status != storage.ToolInvocationWaiting || !row.Matches(intent) {
		return storage.ErrCheckpointConflict
	}
	_, wait, err := decodeStoredToolCall(row.Output)
	if err != nil || wait == nil || wait.WaitID != w.WaitID || wait.Kind != w.Kind {
		return storage.ErrCheckpointConflict
	}
	out, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	event := finishEvent(ctx, row, receipt.Outcome, false)
	event.Tool.DeviceReceipt = receipt.DeviceReceipt
	change := storage.ToolReply{InvocationID: id, Previous: row.Output, Output: out, Event: mustMarshalEvent(event)}
	if err := c.invocations.SaveToolReplyCheckpoint(ctx, cp, delta, reply, change); err != nil {
		return err
	}
	c.notifyEventHub(reply.SessionID)
	return nil
}
