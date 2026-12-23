// Package agent runs durable model/tool turns. The package and its tests can
// be copied into another Go module without installing a provider or database.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// State is a JSON-serializable execution snapshot. Identity returns the stable
// session key and the unique execution ID, respectively.
type State interface {
	Identity() (string, string)
	HasCalls() bool
}

type StepResult[S State] struct {
	State     S
	Wait      string
	Completed bool
}

// Checkpoint contains one committed model/tool boundary. HasCalls determines
// the next operation; a wait always takes precedence over executing it.
type Checkpoint[S State] struct {
	StepResult[S]
	Revision  uint64
	Steps     int
	WaitOwner string
}

func (cp Checkpoint[S]) WaitID() string { return fmt.Sprintf("%s:%d", cp.WaitOwner, cp.Steps) }

type Session[S State] struct{ Store Store }

func (s Session[S]) Load(ctx context.Context, id string) (Checkpoint[S], error) {
	raw, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return Checkpoint[S]{}, err
	}
	var cp Checkpoint[S]
	if err = json.Unmarshal(raw.Payload, &cp); err != nil {
		return cp, fmt.Errorf("decode execution checkpoint: %w", err)
	}
	run, execution := cp.State.Identity()
	if id == "" || raw.ExecutionID == "" || run != id || execution != raw.ExecutionID || cp.Revision != raw.Revision || cp.Revision == 0 {
		return cp, errors.New("invalid execution checkpoint identity")
	}
	return cp, nil
}

func (s Session[S]) Delete(ctx context.Context, id string) error {
	current, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	return s.Store.DeleteCheckpoint(ctx, id, current.ExecutionID, current.Revision)
}

func (s Session[S]) Create(ctx context.Context, cp Checkpoint[S]) error {
	cp.Revision = 0
	return s.commit(ctx, &cp, nil)
}

// Save advances the checkpoint by one revision using a conditional write.
// A failed write leaves the revision unchanged. Only the driver consumes replies.
func (s Session[S]) Save(ctx context.Context, cp *Checkpoint[S]) error { return s.commit(ctx, cp, nil) }

func (s Session[S]) commit(ctx context.Context, cp *Checkpoint[S], consume *ResumeInput) error {
	run, execution := cp.State.Identity()
	if run == "" || execution == "" {
		return errors.New("missing execution identity")
	}
	next := *cp
	next.Revision++
	payload, err := json.Marshal(next)
	if err != nil {
		return err
	}
	err = s.Store.SaveCheckpoint(ctx, Record{RunID: run, ExecutionID: execution, Revision: next.Revision, Payload: payload}, consume)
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

type Result[S State] struct {
	Status       string
	BudgetReason string
	Final        *S
}

const BudgetWait = "token_budget"

// Harness is the shared execution driver. A step returns the next snapshot,
// which is committed before dispatching another model or tool call.
type Harness[S State] struct {
	Session Session[S]
	Model   func(context.Context, Checkpoint[S]) (StepResult[S], error)
	// Tools receives the session to persist an invocation before performing effects.
	Tools                     func(context.Context, *Checkpoint[S], Session[S]) (StepResult[S], error)
	ApplyReply                func(*Checkpoint[S], []byte) error
	Restore                   func(*S)
	Delegating                func(S) bool
	MaxSteps                  int
	ModelTimeout, ToolTimeout time.Duration
	Limiter                   *Limiter
}

func (h Harness[S]) validate() error {
	if h.Session.Store == nil || h.Model == nil || h.Tools == nil {
		return errors.New("store, model and tool handlers are required")
	}
	if h.MaxSteps < 0 || h.ModelTimeout < 0 || h.ToolTimeout < 0 {
		return errors.New("negative execution limit")
	}
	return nil
}

// Start creates a new checkpoint. A session with an existing checkpoint must
// be resumed or explicitly cleared by its owner before another execution starts.
func (h Harness[S]) Start(ctx context.Context, state S) (Result[S], error) {
	if err := h.validate(); err != nil {
		return Result[S]{}, err
	}
	cp := Checkpoint[S]{StepResult: StepResult[S]{State: state}}
	if err := h.Session.commit(ctx, &cp, nil); err != nil {
		return Result[S]{}, err
	}
	return h.run(ctx, cp)
}

// Resume advances a persisted execution. A reply must match the current
// wait exactly. Passing nil leaves unanswered interactive waits in place.
func (h Harness[S]) Resume(ctx context.Context, id string, reply *ResumeInput) (Result[S], error) {
	if err := h.validate(); err != nil {
		return Result[S]{}, err
	}
	cp, err := h.Session.Load(ctx, id)
	if err != nil {
		return Result[S]{}, err
	}
	if cp.Completed {
		return Result[S]{}, errors.New("task already completed")
	}
	if h.Restore != nil {
		h.Restore(&cp.State)
	}
	if cp.Wait != "" {
		if cp.Wait == BudgetWait && reply != nil {
			return Result[S]{}, errors.New("token budget does not accept replies")
		}
		if cp.Wait != BudgetWait {
			if reply == nil {
				return Result[S]{Status: StatusWaiting}, nil
			}
			if reply.RunID != id || reply.InvocationID != cp.WaitOwner || reply.CallID != cp.WaitID() {
				return Result[S]{}, errors.New("reply does not match current wait")
			}
			if h.ApplyReply == nil {
				return Result[S]{}, errors.New("no reply handler")
			}
			if err := h.ApplyReply(&cp, reply.Payload); err != nil {
				return Result[S]{}, err
			}
		}
		cp.Wait = ""
		if err := h.Session.commit(ctx, &cp, reply); err != nil {
			return Result[S]{}, err
		}
	} else if reply != nil {
		return Result[S]{}, errors.New("no pending request")
	}
	return h.run(ctx, cp)
}

func (h Harness[S]) run(ctx context.Context, cp Checkpoint[S]) (Result[S], error) {
	run, execution := cp.State.Identity()
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return Result[S]{Status: StatusCancelled}, err
		}
		if h.MaxSteps > 0 && n >= h.MaxSteps {
			return Result[S]{Status: StatusBudget, BudgetReason: "max_steps"}, nil
		}
		step, err := h.step(ctx, &cp)
		if err != nil {
			if ctx.Err() != nil {
				return Result[S]{Status: StatusCancelled}, ctx.Err()
			}
			return Result[S]{Status: StatusFailed}, err
		}
		if r, e := step.State.Identity(); r != run || e != execution || step.Completed && step.Wait != "" {
			return Result[S]{Status: StatusFailed}, errors.New("invalid step transition")
		}
		cp.StepResult = step
		cp.Steps++
		if cp.Wait != "" {
			cp.WaitOwner = execution
		}
		if err := h.Session.commit(ctx, &cp, nil); err != nil {
			if ctx.Err() != nil {
				return Result[S]{Status: StatusCancelled}, ctx.Err()
			}
			return Result[S]{Status: StatusFailed}, err
		}
		if cp.Completed {
			return Result[S]{Status: StatusCompleted, Final: &cp.State}, nil
		}
		if cp.Wait != "" {
			return Result[S]{Status: StatusWaiting}, nil
		}
	}
}

func (h Harness[S]) step(ctx context.Context, cp *Checkpoint[S]) (out StepResult[S], err error) {
	defer CatchPanic("agent step", &err)
	// Waiting on another turn must never occupy its last available slot.
	if h.Limiter != nil && (h.Delegating == nil || !h.Delegating(cp.State)) {
		if err := h.Limiter.acquire(ctx); err != nil {
			return out, err
		}
		defer h.Limiter.release()
	}
	timeout := h.ModelTimeout
	tools := cp.State.HasCalls()
	if tools {
		timeout = h.ToolTimeout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if tools {
		return h.Tools(ctx, cp, h.Session)
	}
	return h.Model(ctx, *cp)
}

// A host callback can panic on a worker goroutine. Leave the checkpoint and
// any started invocation in place for recovery. Panic values can contain secrets.
func CatchPanic(operation string, err *error) {
	if v := recover(); v != nil {
		*err = fmt.Errorf("%s panicked (%T)", operation, v)
	}
}
