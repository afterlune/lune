package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/storage"
)

func (r *turnContext) Respond(ctx context.Context, input *model.ResponseInput) (*model.Response, error) {
	if pending, err := r.HasPending(); err != nil {
		return nil, fmt.Errorf("inspect pending task: %w", err)
	} else if pending {
		return nil, errors.New("a task is paused in this session; use /continue or start a new session")
	}
	runID := r.runID()
	transcript := r.SessionHistory()
	modelContext := r.ModelContextHistory()
	result, err := r.agent.StartWithTranscript(ctx, runID, modelContext, transcript, input, r.taskOptions, r.Checkpoints, r.options())
	return r.finish(ctx, result, err)
}

func (r *turnContext) Resume(ctx context.Context, input *storage.ResumeInput) (*model.Response, error) {
	result, err := r.agent.Recover(ctx, r.runID(), input, r.Checkpoints, r.options())
	return r.finish(ctx, result, err)
}

func (r *turnContext) HasPending() (bool, error) {
	return r.HasPendingFor(r.sessionID, context.Background())
}

func (r checkpointReader) HasPendingFor(sessionID string, ctx context.Context) (bool, error) {
	cp, err := r.Checkpoints.Load(ctx, r.CheckpointID(sessionID))
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !cp.Completed, nil
}

func (r *turnContext) options() agentloop.Options {
	return agentloop.Options{PermissionOverride: r.taskOptions.PermissionOverride, MaxSteps: r.taskOptions.Execution.MaxSteps, Limiter: r.limiter}
}

func (r *turnContext) finish(ctx context.Context, result agentloop.Result, runErr error) (*model.Response, error) {
	if result.Final != nil {
		state := *result.Final
		r.lastState = &state
	}
	if result.Status == agentloop.StatusCompleted {
		if result.Final == nil {
			if !r.deferCompletedCleanup {
				if err := r.deleteCompletedRun(ctx); err != nil {
					runErr = errors.Join(runErr, err)
				}
			}
			return nil, errors.Join(runErr, errors.New("agent completed without a final state"))
		}
		state := result.Final
		history := model.NewResponseInputItems(state.History.Items...)
		r.historyMu.Lock()
		r.history = history
		transcript := state.Transcript
		if transcript.Items == nil && transcript.Text == nil {
			transcript = state.History
		}
		r.transcript = model.NewResponseInputItems(responseHistoryItems(&transcript)...)
		r.historyMu.Unlock()
		response := state.FinalResponse
		if !r.deferCompletedCleanup {
			if err := r.persistSessionHistory(); err != nil {
				return response, errors.Join(runErr, fmt.Errorf("persist completed session history: %w", err))
			}
		}
		if response == nil {
			if !r.deferCompletedCleanup {
				if err := r.deleteCompletedRun(ctx); err != nil {
					runErr = errors.Join(runErr, err)
				}
			}
			if state.TaskError != "" {
				return nil, errors.Join(runErr, errors.New(state.TaskError))
			}
			return nil, errors.Join(runErr, errors.New("agent completed without a final response"))
		}
		if !r.deferCompletedCleanup {
			if err := r.deleteCompletedRun(ctx); err != nil {
				return response, errors.Join(runErr, err)
			}
		}
		if state.TaskError != "" {
			return response, errors.Join(runErr, errors.New(state.TaskError))
		}
		return response, runErr
	}
	if result.Status == agentloop.StatusCancelled || result.Status == agentloop.StatusBudget || result.Status == agentloop.StatusWaiting {
		attrs := []any{"run_id", r.runID(), "status", result.Status}
		if result.BudgetReason != "" {
			attrs = append(attrs, "budget_reason", string(result.BudgetReason))
		}
		r.logger.Warn("agent task remains resumable", attrs...)
		if result.Status == agentloop.StatusWaiting || result.Status == agentloop.StatusBudget {
			if result.Status == agentloop.StatusBudget {
				return nil, &TaskPausedError{BudgetReason: BudgetReason(result.BudgetReason)}
			}
			waitingForTokens, inspectErr := r.waitingForTokenBudget(ctx)
			if inspectErr != nil {
				return nil, fmt.Errorf("inspect token budget pause: %w", inspectErr)
			}
			if waitingForTokens {
				return nil, &TaskPausedError{BudgetReason: BudgetMaxTokens}
			}
			return nil, ErrTaskPaused
		}
		if result.Status == agentloop.StatusCancelled {
			return nil, errors.Join(runErr, ErrExecutionCancelled)
		}
	}
	return nil, runErr
}

func (r *turnContext) waitingForTokenBudget(ctx context.Context) (bool, error) {
	if r == nil || r.Checkpoints.Store == nil {
		return false, nil
	}
	cp, err := r.Checkpoints.Load(ctx, r.runID())
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return cp.Wait == agentloop.TokenBudgetContinuation, nil
}

func (r *turnContext) deleteCompletedRun(ctx context.Context) error {
	err := r.Checkpoints.Delete(context.WithoutCancel(ctx), r.runID())
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete completed task checkpoint: %w", err)
	}
	return nil
}
