// Package lune runs durable model/tool turns. The package and its tests can
// be copied into another Go module without installing a provider or database.
package lune

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

type QueuedInput struct {
	Text     string
	FollowUp bool
}

func hasSteering(inputs []QueuedInput) bool {
	return slices.ContainsFunc(inputs, func(i QueuedInput) bool { return !i.FollowUp })
}

// Checkpoint contains one committed model/tool boundary.
type Checkpoint[S State] struct {
	Inputs []QueuedInput
	StepResult[S]
	Revision  uint64
	Steps     int
	WaitOwner string
	previous  string
}

func (cp *Checkpoint[S]) matches(id, execution string) bool {
	run, turn := cp.State.Identity()
	return run == id && turn == execution
}

func (cp Checkpoint[S]) WaitID() string { return fmt.Sprintf("%s:%d", cp.WaitOwner, cp.Steps) }

type Checkpoints[S State] struct {
	Store Store
	// Write optionally persists the typed snapshot before JSON encoding.
	// It must enforce the same atomic revision and reply checks as Store,
	// and LoadCheckpoint must reconstruct the complete JSON record.
	Write func(context.Context, Record, Checkpoint[S], *ResumeInput) error
	save  func(context.Context, *Checkpoint[S], *ResumeInput) error
}

func (s Checkpoints[S]) Load(ctx context.Context, id string) (Checkpoint[S], error) {
	raw, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return Checkpoint[S]{}, err
	}
	return DecodeCheckpoint[S](id, raw)
}

// DecodeCheckpoint checks the same invariants for both direct loads and transactional reads.
func DecodeCheckpoint[S State](id string, raw Record) (Checkpoint[S], error) {
	var cp Checkpoint[S]
	if err := json.Unmarshal(raw.Payload, &cp); err != nil {
		return cp, fmt.Errorf("decode execution checkpoint: %w", err)
	}
	if id == "" || raw.ExecutionID == "" || !cp.matches(id, raw.ExecutionID) || cp.Revision != raw.Revision || cp.Revision == 0 {
		return cp, errors.New("invalid execution checkpoint identity")
	}
	return cp, nil
}

func (s Checkpoints[S]) Delete(ctx context.Context, id string) error {
	current, err := s.Store.LoadCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	return s.Store.DeleteCheckpoint(ctx, id, current.ExecutionID, current.Revision)
}

func (s Checkpoints[S]) Create(ctx context.Context, cp Checkpoint[S]) error {
	cp.Revision = 0
	return s.commit(ctx, &cp, nil)
}

// Save advances the checkpoint by one revision using a conditional write.
// A failed write leaves the revision unchanged. Only the driver consumes replies.
func (s Checkpoints[S]) Save(ctx context.Context, cp *Checkpoint[S]) error {
	return s.commit(ctx, cp, nil)
}

func (s Checkpoints[S]) commit(ctx context.Context, cp *Checkpoint[S], consume *ResumeInput) error {
	if s.save != nil {
		return s.save(ctx, cp, consume)
	}
	run, execution := cp.State.Identity()
	if run == "" || execution == "" {
		return errors.New("missing execution identity")
	}
	next := *cp
	next.Revision++
	record := Record{PreviousExecutionID: cp.previous, RunID: run, ExecutionID: execution, Revision: next.Revision}
	var err error
	if s.Write != nil {
		err = s.Write(ctx, record, next, consume)
	} else {
		record.Payload, err = json.Marshal(next)
		if err == nil {
			err = s.Store.SaveCheckpoint(ctx, record, consume)
		}
	}
	if err == nil {
		cp.previous = ""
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
	Answer       string
	BudgetReason string
	Final        *S
	// Revision identifies the committed checkpoint containing Final.
	Revision uint64
}

const BudgetWait = "token_budget"

// Loop is the shared execution driver. A step returns the next snapshot,
// which is committed before dispatching another model or tool call.
type Loop[S State] struct {
	ID    string
	check func(S) error
	// Begin returns a fresh state for a new turn. A completed predecessor, if
	// present, is replaced atomically using its revision.
	Begin   func(context.Context, string, Content, *S) (S, error)
	Answer  func(S) string
	Input   func(*S, string, bool) error
	Resolve func(*S, string, Content) error
	Fork    func(S, string) (S, error)

	Checkpoints Checkpoints[S]
	Model       func(context.Context, Checkpoint[S]) (StepResult[S], error)
	// Tools receives the session to persist an invocation before performing effects.
	Tools                     func(context.Context, *Checkpoint[S], Checkpoints[S]) (StepResult[S], error)
	ApplyReply                func(*Checkpoint[S], []byte) error
	Restore                   func(*S)
	Delegating                func(S) bool
	MaxSteps                  int
	ModelTimeout, ToolTimeout time.Duration
	Limiter                   *Limiter
}

func (h Loop[S]) validate() error {
	if h.Checkpoints.Store == nil || h.Model == nil || h.Tools == nil {
		return errors.New("store, model and tool handlers are required")
	}
	if h.MaxSteps < 0 || h.ModelTimeout < 0 || h.ToolTimeout < 0 {
		return errors.New("negative execution limit")
	}
	return nil
}

// Resume advances a persisted execution. A reply must match the current
// wait exactly. Passing nil leaves unanswered interactive waits in place.
func (h Loop[S]) resume(ctx context.Context, cp Checkpoint[S], reply *ResumeInput) (Result[S], error) {
	id, execution := cp.State.Identity()
	if h.Restore != nil {
		h.Restore(&cp.State)
		if !cp.matches(id, execution) {
			return Result[S]{}, ErrCheckpointConflict
		}
	}
	switch {
	case cp.Wait == "":
		if reply != nil {
			return Result[S]{}, errors.New("no pending request")
		}
		// Acknowledged steering must reach the first model request after a restart.
		if cp.State.HasCalls() || !hasSteering(cp.Inputs) {
			return h.run(ctx, cp)
		}
	case cp.Wait == BudgetWait:
		if reply != nil {
			return Result[S]{}, errors.New("token budget does not accept replies")
		}
	case reply == nil:
		return Result[S]{Status: StatusWaiting}, nil
	case reply.RunID != id || reply.InvocationID != cp.WaitOwner || reply.CallID != cp.WaitID():
		return Result[S]{}, errors.New("reply does not match current wait")
	case h.ApplyReply == nil:
		return Result[S]{}, errors.New("no reply handler")
	default:
		if err := h.ApplyReply(&cp, reply.Payload); err != nil {
			return Result[S]{}, err
		}
	}
	cp.Wait = ""
	if err := h.Checkpoints.commit(ctx, &cp, reply); err != nil {
		return Result[S]{}, err
	}
	return h.run(ctx, cp)
}

func (h Loop[S]) run(ctx context.Context, cp Checkpoint[S]) (Result[S], error) {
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
			return stepFailure[S](ctx, err)
		}
		if r, e := step.State.Identity(); r != run || e != execution || step.Completed && step.Wait != "" {
			return Result[S]{Status: StatusFailed}, errors.New("invalid step transition")
		}
		cp.StepResult = step
		cp.Steps++
		if cp.Wait != "" {
			cp.WaitOwner = execution
		}
		if err := h.Checkpoints.commit(ctx, &cp, nil); err != nil {
			return stepFailure[S](ctx, err)
		}
		if cp.Completed {
			r := Result[S]{Status: StatusCompleted, Final: &cp.State, Revision: cp.Revision}
			if h.Answer != nil {
				r.Answer = h.Answer(cp.State)
			}
			return r, nil
		}
		if cp.Wait != "" {
			return Result[S]{Status: StatusWaiting}, nil
		}
	}
}

func stepFailure[S State](ctx context.Context, err error) (Result[S], error) {
	if ctx.Err() != nil {
		return Result[S]{Status: StatusCancelled}, ctx.Err()
	}
	return Result[S]{Status: StatusFailed}, err
}

func (h Loop[S]) step(ctx context.Context, cp *Checkpoint[S]) (out StepResult[S], err error) {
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
		return h.Tools(ctx, cp, h.Checkpoints)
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
