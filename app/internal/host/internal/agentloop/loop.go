package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type StepResult = lune.StepResult[State]
type Checkpoint = lune.Checkpoint[State]
type Checkpoints = lune.Checkpoints[State]
type Result = lune.Result[State]

const (
	StatusCompleted = lune.StatusCompleted
	StatusWaiting   = lune.StatusWaiting
	StatusCancelled = lune.StatusCancelled
	StatusBudget    = lune.StatusBudget
	StatusFailed    = lune.StatusFailed
)

func (s State) Identity() (string, string) { return s.RunID, s.ExecutionID }

type Options struct {
	ExecutionID        string
	Revision           uint64
	PermissionOverride string
	Limiter            *lune.Limiter
}

func (a *Agent) session(ctx context.Context, id string, store Checkpoints, opts Options) (*lune.Session[State], error) {
	// Only the batch loaded by Continue can have receipts ahead of its checkpoint.
	var restoring bool
	var reader *executionReader
	if db, ok := store.Store.(storage.ConversationStore); ok && store.Write != nil {
		reader = &executionReader{CheckpointStore: store.Store, db: db}
		store.Store = reader
	}
	return (lune.Loop[State]{ID: id,
		Checkpoints: store, Limiter: opts.Limiter, MaxSteps: a.options.Execution.MaxSteps,
		ModelTimeout: a.options.Execution.ModelTimeout, ToolTimeout: a.options.Execution.ToolTimeout,
		Delegating: a.delegating, ApplyReply: func(cp *Checkpoint, data []byte) error { return a.applyReply(ctx, cp, data) },
		Restore: func(s *State) {
			restoring = s.HasCalls()
			reader.restore(s)
			s.markCommitted()
			s.Execution = a.options.Execution
			a.options.Logger.Info("agent execution", "execution_id", s.ExecutionID)
			// The runtime intersects the persisted mode with the resumer’s limit.
			if opts.PermissionOverride != "" {
				s.PermissionOverride = opts.PermissionOverride
			}
		},
		Model: func(ctx context.Context, cp Checkpoint) (StepResult, error) {
			cp.State.markCommitted()
			return a.requestModel(ctx, strconv.FormatUint(cp.Revision, 10), cp.State)
		},
		Tools: func(ctx context.Context, cp *Checkpoint, _ Checkpoints) (StepResult, error) {
			cp.State.markCommitted()
			if restoring {
				restoring = false
				return a.resumeBatch(ctx, cp.State)
			}
			return a.executeTool(ctx, cp.State)
		},
	}).NewSession()
}

func (a *Agent) Recover(ctx context.Context, id string, reply *storage.ResumeInput, store Checkpoints, options Options) (Result, error) {
	defer a.options.CacheWire.LogSummary(context.WithoutCancel(ctx), a.options.Logger)
	ctx, finish := WithCompactionScope(ctx)
	defer finish()
	s, err := a.session(ctx, id, store, options)
	if err != nil {
		return Result{}, err
	}
	var exec *lune.Execution[State]
	if options.ExecutionID != "" || options.Revision != 0 {
		exec, err = s.ContinueAt(ctx, options.ExecutionID, options.Revision, reply)
	} else {
		exec, err = s.Continue(ctx, reply)
	}
	if err != nil {
		return Result{}, err
	}
	return exec.Wait(context.Background())
}

func (s State) matchesExternalWait(id string) bool {
	w := s.PendingExternalWait
	if w == nil || id == "" || id != w.WaitID {
		return false
	}
	if !s.HasCalls() {
		return w.CallID == "" && w.Tool == ""
	}
	if s.PendingIndex < 0 || s.PendingIndex >= len(s.PendingCalls) {
		return false
	}
	c := s.PendingCalls[s.PendingIndex]
	return c.CallID != "" && w.CallID == c.CallID && w.Tool == c.Name
}

func validDecision(d tool.ApprovalDecision) bool {
	return d == tool.ApprovalAllowOnce || d == tool.ApprovalAllowSession || d == tool.ApprovalDeny
}

func (a *Agent) applyReply(ctx context.Context, cp *Checkpoint, data []byte) error {
	s := &cp.State
	switch cp.Wait {
	case ToolApprovalContinuation:
		var answer ToolApprovalResponse
		if err := json.Unmarshal(data, &answer); err != nil {
			return err
		}
		if !s.approvalMatchesCurrentCall() || !validDecision(answer.Decision) {
			return errors.New("invalid approval reply")
		}
		if answer.Fingerprint != "" {
			s.PendingApproval.Fingerprint = answer.Fingerprint
		}
		s.ApprovalDecision = answer.Decision
	case ModelRecoveryContinuation:
		if s.ModelFailure == nil || time.Now().Before(s.ModelFailure.ServerUntil) || !s.ModelFailure.Automatic && time.Now().Before(s.ModelFailure.RetryNotBefore) {
			return errors.New("model retry is not ready")
		}
		if a.options.ModelObserver != nil {
			a.options.ModelObserver(*s, "resumed", *s.ModelFailure)
		}
		if s.ModelFailure.Automatic {
			s.RetryAttempts, s.RetryUncertain = s.ModelFailure.Attempts, s.ModelFailure.Uncertain
		} else {
			s.RetryAttempts, s.RetryUncertain = 0, 0
		}
		s.ModelFailure = nil
	case ExternalWaitContinuation:
		var answer ExternalWaitResponse
		if err := json.Unmarshal(data, &answer); err != nil {
			return err
		}
		// Finalization hooks without a business ID use the checkpoint wait ID.
		w := s.PendingExternalWait
		anonymous := w != nil && w.WaitID == "" && !s.HasCalls() && w.CallID == "" && w.Tool == "" && answer.WaitID == cp.WaitID()
		if !anonymous && !s.matchesExternalWait(answer.WaitID) {
			return errors.New("external reply does not match pending wait")
		}
		if w != nil && (w.Kind == tool.DeviceReceiptKind) != (len(answer.DeviceReceipt) != 0) {
			return errors.New("device evidence does not match pending wait")
		}
		if len(s.PendingCalls) == 0 {
			// A finalization hook parked the turn without a tool call.
			s.PendingExternalWait = nil
		} else {
			if _, exists := s.PendingReceipts[s.PendingIndex]; exists {
				return errors.New("external wait already has a result")
			}
			kind := model.OutcomeSuccess
			if answer.Err != "" {
				kind = model.OutcomeFailure
			}
			s.bufferReceipt(s.PendingIndex, ToolReceipt{CallID: w.CallID, DeviceReceipt: answer.DeviceReceipt, Outcome: model.ToolOutcome{Kind: kind}, Output: a.formatExternalWaitOutput(ctx, &answer)})
		}
	default:
		return errors.New("unknown execution wait")
	}
	return nil
}
