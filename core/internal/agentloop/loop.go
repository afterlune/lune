package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/afterlune/lune/core/storage"
	"github.com/afterlune/lune/core/tool"
)

type StepResult struct {
	State     State
	Wait      string
	Completed bool
}

// Checkpoint contains one committed model/tool boundary. PendingCalls determines
// the next operation; a wait always takes precedence over executing it.
type Checkpoint struct {
	StepResult
	Revision  uint64
	Steps     int
	WaitOwner string
}

func (cp Checkpoint) WaitID() string { return fmt.Sprintf("%s:%d", cp.WaitOwner, cp.Steps) }

type Checkpoints struct{ Store storage.CheckpointStore }

func (s Checkpoints) Load(ctx context.Context, id string) (Checkpoint, error) {
	raw, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return Checkpoint{}, err
	}
	var cp Checkpoint
	if err = json.Unmarshal(raw.Payload, &cp); err != nil {
		return cp, fmt.Errorf("decode execution checkpoint: %w", err)
	}
	if id == "" || raw.ExecutionID == "" || cp.State.RunID != id || cp.State.ExecutionID != raw.ExecutionID || cp.Revision != raw.Revision || cp.Revision == 0 {
		return cp, errors.New("invalid execution checkpoint identity")
	}
	return cp, nil
}

func (s Checkpoints) Delete(ctx context.Context, id string) error {
	current, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	return s.Store.DeleteCheckpoint(ctx, id, current.ExecutionID, current.Revision)
}

func (s Checkpoints) Create(ctx context.Context, cp Checkpoint) error {
	cp.Revision = 0
	return s.save(ctx, &cp, nil)
}

func (s Checkpoints) save(ctx context.Context, cp *Checkpoint, consume *storage.ResumeInput) error {
	next := *cp
	next.Revision++
	payload, err := json.Marshal(next)
	if err != nil {
		return err
	}
	err = s.Store.SaveCheckpoint(ctx, storage.Checkpoint{RunID: cp.State.RunID, ExecutionID: cp.State.ExecutionID, Revision: next.Revision, Payload: payload}, consume)
	if err == nil {
		cp.Revision = next.Revision
	}
	return err
}

const (
	StatusCompleted = "completed"
	StatusWaiting   = "waiting"
	StatusCancelled = "cancelled"
	StatusBudget    = "budget"
	StatusFailed    = "failed"
)

type Result struct {
	Status       string
	BudgetReason string
	Final        *State
}

type Options struct {
	PermissionOverride string
	MaxSteps           int
	Limiter            *Limiter
}

func (a *Agent) Recover(ctx context.Context, id string, reply *storage.ResumeInput, store Checkpoints, options Options) (Result, error) {
	cp, err := store.Load(ctx, id)
	if err != nil {
		return Result{}, err
	}
	if cp.Completed {
		return Result{}, errors.New("task already completed")
	}
	// The runtime has already intersected the saved mode with the resumer's limit.
	if options.PermissionOverride != "" {
		cp.State.PermissionOverride = options.PermissionOverride
	}
	if cp.Wait != "" {
		if cp.Wait == TokenBudgetContinuation && reply != nil {
			return Result{}, errors.New("token budget does not accept replies")
		}
		if cp.Wait != TokenBudgetContinuation {
			if reply == nil {
				return Result{Status: StatusWaiting}, nil
			}
			if reply.RunID != id || reply.InvocationID != cp.WaitOwner || reply.CallID != cp.WaitID() {
				return Result{}, errors.New("reply does not match current wait")
			}
			if err := a.applyReply(&cp, reply.Payload); err != nil {
				return Result{}, err
			}
		}
		cp.Wait = ""
		if err := store.save(ctx, &cp, reply); err != nil {
			return Result{}, err
		}
	} else if reply != nil {
		return Result{}, errors.New("no pending request")
	}
	return a.run(ctx, cp, store, options)
}

func (a *Agent) applyReply(cp *Checkpoint, data []byte) error {
	s := &cp.State
	switch cp.Wait {
	case ToolApprovalContinuation:
		var answer ToolApprovalResponse
		if err := json.Unmarshal(data, &answer); err != nil {
			return err
		}
		if s.PendingApproval == nil || (answer.Decision != tool.ApprovalAllowOnce && answer.Decision != tool.ApprovalAllowSession && answer.Decision != tool.ApprovalDeny) {
			return errors.New("invalid approval reply")
		}
		s.ApprovalDecision = answer.Decision
		s.ApprovalDecisionReady = true
	case ModelRecoveryContinuation:
		if s.ModelFailure == nil || time.Now().Before(s.ModelFailure.RetryNotBefore) {
			return errors.New("model retry is not ready")
		}
		if a.options.ModelObserver != nil {
			a.options.ModelObserver(*s, "resumed", *s.ModelFailure)
		}
		s.ModelFailure = nil
	case ExternalWaitContinuation:
		var answer ExternalWaitResponse
		if err := json.Unmarshal(data, &answer); err != nil {
			return err
		}
		if s.PendingExternalWait == nil || answer.WaitID != "" && answer.WaitID != s.PendingExternalWait.WaitID {
			return errors.New("external reply does not match pending wait")
		}
		if len(s.PendingCalls) == 0 {
			// A finalization hook parked the turn without a tool call.
			s.PendingExternalWait = nil
		} else {
			s.ExternalWaitResult = &answer
			s.ExternalWaitReady = true
		}
	default:
		return errors.New("unknown execution wait")
	}
	return nil
}

func (a *Agent) run(ctx context.Context, cp Checkpoint, store Checkpoints, opts Options) (Result, error) {
	ctx, finish := WithCompactionScope(ctx)
	defer finish()
	a.options.Logger.InfoContext(ctx, "agent execution", "execution_id", cp.State.ExecutionID, "steps", cp.Steps)
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return Result{Status: StatusCancelled}, err
		}
		if opts.MaxSteps > 0 && n >= opts.MaxSteps {
			return Result{Status: StatusBudget, BudgetReason: "max_steps"}, nil
		}
		step, err := a.step(ctx, cp, opts)
		if err != nil {
			if ctx.Err() != nil {
				return Result{Status: StatusCancelled}, ctx.Err()
			}
			return Result{Status: StatusFailed}, err
		}
		cp.StepResult = step
		cp.Steps++
		if cp.Wait != "" {
			cp.WaitOwner = cp.State.ExecutionID
		}
		if err := store.save(ctx, &cp, nil); err != nil {
			if ctx.Err() != nil {
				return Result{Status: StatusCancelled}, ctx.Err()
			}
			return Result{Status: StatusFailed}, err
		}
		if cp.Completed {
			return Result{Status: StatusCompleted, Final: &cp.State}, nil
		}
		if cp.Wait != "" {
			return Result{Status: StatusWaiting}, nil
		}
	}
}

func (a *Agent) step(ctx context.Context, cp Checkpoint, opts Options) (out StepResult, err error) {
	defer catchPanic("agent step", &err)
	// Waiting on another turn must never occupy its last available slot.
	if opts.Limiter != nil && !a.delegating(cp.State) {
		if err := opts.Limiter.acquire(ctx); err != nil {
			return out, err
		}
		defer opts.Limiter.release()
	}
	timeout := a.options.Execution.ModelTimeout
	tools := len(cp.State.PendingCalls) > 0
	if tools {
		timeout = a.options.Execution.ToolTimeout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if tools {
		return a.executeTool(ctx, cp.State)
	}
	return a.requestModel(ctx, strconv.FormatUint(cp.Revision, 10), cp.State)
}

// A host callback can panic on a worker goroutine. Leave the checkpoint and
// any started invocation in place for recovery. Panic values can contain secrets.
func catchPanic(operation string, err *error) {
	if v := recover(); v != nil {
		*err = fmt.Errorf("%s panicked (%T)", operation, v)
	}
}
