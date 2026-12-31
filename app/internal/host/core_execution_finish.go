package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

// runOutcome is produced by execution and committed exclusively by its queue worker.
type runOutcome struct {
	conversation *storage.CheckpointRef
	// Scope rejection must not consume a paused checkpoint or retain a
	// synthetic input, even when an interrupt races admission.
	rejected       bool
	extensions     map[string]json.RawMessage
	permissionMode string
	noInteractive  bool
	cleanupErr     error
	Status         TaskStatus
	Response       json.RawMessage
	History        json.RawMessage
	Origins        []storage.Origin
	ModelContext   json.RawMessage
	ContextKey     string
	AgentContext   json.RawMessage
	BudgetReason   BudgetReason
	Approvals      []ApprovalRequest
	ExternalWaits  []ExternalWaitInfo
	ModelFailure   *ModelFailure
	Err            error
}

func failedRun(err error) runOutcome {
	status := TaskFailed
	if errors.Is(err, errExecutionInterrupted) {
		status = TaskCancelled
	}
	return runOutcome{Status: status, Err: err}
}

func (taskRuntime *turnContext) outcome(ctx context.Context, response *model.Response, runErr error) runOutcome {
	sessionID := taskRuntime.sessionID

	err := runErr
	paused := errors.Is(err, ErrTaskPaused)
	cancelled := errors.Is(err, ErrExecutionCancelled)
	var modelFailure *ModelFailure
	var approvals []ApprovalRequest
	var externalWaits []ExternalWaitInfo
	if paused {
		cp, readErr := taskRuntime.summaryFor(ctx, sessionID)
		if readErr != nil && !errors.Is(readErr, storage.ErrNotFound) {
			err = errors.Join(err, readErr)
		} else if readErr == nil {
			modelFailure = cp.State.ModelFailure
			for _, item := range checkpointApprovals(cp) {
				approvals = append(approvals, approvalRequestFromPending(item))
			}
			for _, item := range checkpointWaits(cp) {
				externalWaits = append(externalWaits, externalWaitInfoFromPending(item))
			}
		}
	}
	status := TaskCompleted
	if paused || cancelled {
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
	if status == TaskFailed && !errors.Is(err, errToolNotStarted) {
		if pending, pendingErr := taskRuntime.HasPendingFor(sessionID, ctx); pendingErr == nil && pending {
			status = TaskPaused
		}
	}
	if status == TaskCompleted && response == nil {
		status = TaskFailed
		err = errors.Join(err, errors.New("agent task completed without a response"))
	}
	if final, ok := taskRuntime.LastState(); ok && (status == TaskCompleted || (status == TaskFailed && final.TaskError != "")) {
		outcome, encodeErr := taskRuntime.completedOutcome(sessionID, final, taskRuntime.committedRevision)
		if encodeErr != nil {
			return failedRun(encodeErr)
		}
		if err != nil {
			outcome.Err = err
		}
		return outcome
	}
	outcome := runOutcome{Status: status, Err: err, ModelFailure: modelFailure, Approvals: approvals, ExternalWaits: externalWaits, BudgetReason: budgetReasonFromError(err)}
	if final, ok := taskRuntime.LastState(); ok {
		outcome.extensions = final.Extensions
		outcome.Origins = final.Origins
	}
	if status == TaskPaused || taskRuntime.resume != nil || taskRuntime.taskOptions.Prefix.Transcript.Count != 0 && taskRuntime.SessionHistory() == nil {
		// Only a final checkpoint may replace committed history on resume.
		return outcome
	}
	transcript := taskRuntime.SessionHistory()
	if transcript == nil {
		transcript = model.NewResponseInputItems()
	}
	outcome.History, err = json.Marshal(transcript)
	if err != nil {
		return failedRun(fmt.Errorf("snapshot task transcript: %w", err))
	}
	outcome.ModelContext, err = json.Marshal(taskRuntime.ModelContextHistory())
	if err != nil {
		return failedRun(fmt.Errorf("snapshot model context: %w", err))
	}
	outcome.ContextKey = taskRuntime.ContextKey()
	outcome.AgentContext = taskRuntime.ConversationState()
	return outcome
}

// completedOutcome uses the same checkpoint for a live completion,
// recovery after an interrupted commit, and shutdown.
func (r checkpointReader) completedOutcome(session string, state agentloop.State, revision uint64) (runOutcome, error) {
	status := TaskFailed
	var response json.RawMessage

	agentContext, err := json.Marshal(state.ConversationState())
	if err != nil {
		return runOutcome{}, fmt.Errorf("encode completed agent context: %w", err)
	}
	var ref *storage.CheckpointRef
	var history, modelContext json.RawMessage
	if _, ok := r.Store.(storage.ConversationStore); ok && revision > 0 && state.TranscriptCount() > 0 && len(state.History.Items) > 0 {
		ref = &storage.CheckpointRef{SessionID: session, RunID: state.RunID, ExecutionID: state.ExecutionID, Revision: revision}
		state.Origins = nil
	} else {
		if state.TranscriptCount() != len(state.Transcript.Items) {
			return runOutcome{}, storage.ErrCheckpointConflict
		}
		transcript := state.Transcript
		if transcript.Items == nil && transcript.Text == nil {
			transcript = state.History
		}
		history, err = json.Marshal(&transcript)
		if err != nil {
			return runOutcome{}, fmt.Errorf("encode completed transcript: %w", err)
		}
		modelContext, err = json.Marshal(&state.History)
		if err != nil {
			return runOutcome{}, fmt.Errorf("encode completed model context: %w", err)
		}
	}
	if state.FinalResponse != nil && state.TaskError == "" {
		response, err = json.Marshal(state.FinalResponse)
		if err != nil {
			return runOutcome{}, fmt.Errorf("encode completed turn response: %w", err)
		}
		status = TaskCompleted
	}
	outcome := runOutcome{Status: status, conversation: ref, Response: response, History: history, Origins: state.Origins, ModelContext: modelContext, ContextKey: state.ModelContextKey, AgentContext: agentContext, ModelFailure: state.ModelFailure}
	if state.TaskError != "" {
		outcome.Err = errors.New(state.TaskError)
	}
	outcome.extensions = state.Extensions
	outcome.permissionMode = state.PermissionOverride
	outcome.noInteractive = state.NoInteractiveDecisions
	return outcome, nil
}
