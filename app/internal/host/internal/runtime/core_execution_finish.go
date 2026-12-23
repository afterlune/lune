package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentruntime"
	"github.com/afterlune/lune/app/internal/host/internal/model"
)

// runOutcome is produced by execution and committed exclusively by its queue worker.
type runOutcome struct {
	Status        TaskStatus
	Response      json.RawMessage
	History       json.RawMessage
	ModelContext  json.RawMessage
	ContextKey    string
	AgentContext  json.RawMessage
	BudgetReason  BudgetReason
	Approvals     []ApprovalRequest
	ExternalWaits []ExternalWaitInfo
	ModelFailure  *ModelFailure
	Err           error
}

func failedRun(err error) runOutcome {
	status := TaskFailed
	if errors.Is(err, errExecutionInterrupted) {
		status = TaskCancelled
	}
	return runOutcome{Status: status, Err: err}
}

func (c *Core) finishTaskRun(ctx context.Context, sessionID, executionID string, response *model.Response, runErr error, taskRuntime *agentruntime.Responder) runOutcome {
	explicitlyInterrupted := c.beginTaskFinish(executionID)

	err := runErr
	paused := errors.Is(err, ErrTaskPaused)
	cancelled := errors.Is(err, agentruntime.ErrExecutionCancelled)
	var approvals []ApprovalRequest
	var externalWaits []ExternalWaitInfo
	if paused && !explicitlyInterrupted {
		durableApprovals, approvalErr := taskRuntime.PendingToolApprovals(ctx, sessionID)
		if approvalErr != nil {
			err = errors.Join(err, approvalErr)
		} else if len(durableApprovals) > 0 {
			approvals = make([]ApprovalRequest, 0, len(durableApprovals))
			for _, item := range durableApprovals {
				approvals = append(approvals, approvalRequestFromPending(item))
			}
		}
		durableWaits, waitErr := taskRuntime.PendingExternalWaits(ctx, sessionID)
		if waitErr != nil {
			err = errors.Join(err, waitErr)
		} else if len(durableWaits) > 0 {
			externalWaits = make([]ExternalWaitInfo, 0, len(durableWaits))
			for _, item := range durableWaits {
				externalWaits = append(externalWaits, externalWaitInfoFromPending(item))
			}
		}
	}
	var encoded json.RawMessage
	if response != nil {
		var encodeErr error
		encoded, encodeErr = json.Marshal(response)
		if encodeErr != nil {
			err = errors.Join(err, fmt.Errorf("encode task response: %w", encodeErr))
		}
	}
	status := TaskCompleted
	if explicitlyInterrupted {
		status = TaskCancelled
	} else if paused || cancelled {
		status = TaskPaused
	} else if err != nil {
		status = TaskFailed
		if ctx.Err() != nil {
			status = TaskPaused
		}
	} else if response == nil && ctx.Err() != nil {
		// A cancelled loop can return no response and no error. Preserve its
		// checkpoint instead of reporting a completed turn with no response.
		status = TaskPaused
		err = ctx.Err()
	}
	if !explicitlyInterrupted && !errors.Is(err, errToolNotStarted) {
		if pending, pendingErr := c.hasPending(ctx, sessionID); pendingErr == nil && pending && status != TaskCompleted {
			status = TaskPaused
		}
	}
	if status == TaskCompleted && response == nil {
		status = TaskFailed
		err = errors.Join(err, errors.New("agent task completed without a response"))
	}
	outcome := runOutcome{Status: status, Response: encoded, Err: err, Approvals: approvals, ExternalWaits: externalWaits, BudgetReason: budgetReasonFromError(err)}
	if status != TaskCompleted {
		outcome.Response = nil
	}
	transcript := taskRuntime.SessionHistory()
	if transcript == nil {
		transcript = model.NewResponseInputItems()
	}
	var snapshotErr error
	outcome.History, snapshotErr = json.Marshal(transcript)
	if snapshotErr == nil {
		outcome.ModelContext, snapshotErr = json.Marshal(taskRuntime.ModelContextHistory())
	}
	outcome.ContextKey = taskRuntime.ContextKey()
	outcome.AgentContext = taskRuntime.ConversationState()
	if snapshotErr != nil {
		outcome.Status = TaskFailed
		outcome.Response = nil
		outcome.Err = errors.Join(outcome.Err, fmt.Errorf("snapshot task conversation: %w", snapshotErr))
	}
	if final, found := taskRuntime.LastState(); outcome.Status == TaskFailed && found && final.TaskError != "" {
		outcome.ModelFailure = final.ModelFailure
	}
	return outcome
}
