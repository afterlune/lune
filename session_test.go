package lune_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune"
)

type failedCompletion struct {
	lune.Memory
	failed chan struct{}
}

func (m *failedCompletion) SaveCheckpoint(ctx context.Context, record lune.Record, reply *lune.ResumeInput) error {
	var cp lune.Checkpoint[lune.Conversation]
	if err := json.Unmarshal(record.Payload, &cp); err != nil {
		return err
	}
	if r := cp.State.Receipts["a"]; r.Completed && !r.Manual {
		close(m.failed)
		return errors.New("completion write failed")
	}
	return m.Memory.SaveCheckpoint(ctx, record, reply)
}

func TestParallelRecoveryAfterPartialFailure(t *testing.T) {
	t.Run("tool", func(t *testing.T) { checkParallelRecovery(t, false) })
	t.Run("store", func(t *testing.T) { checkParallelRecovery(t, true) })
}

func checkParallelRecovery(t *testing.T, failStore bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var calls atomic.Int32
	both := make(chan struct{})
	fault := &failedCompletion{failed: make(chan struct{})}
	var store lune.Store = &lune.Memory{}
	if failStore {
		store = fault
	}
	cfg := lune.Config{Authorize: allowTestTool, Limits: lune.Limits{MaxParallel: 2}, Store: store, Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		if len(r.Context) == 1 {
			return lune.Turn{Calls: []lune.Call{{ID: "a", Name: "write", Input: "a"}, {ID: "b", Name: "write", Input: "b"}}}, nil
		}
		return lune.Turn{Text: r.Context[1].Output.Display() + "|" + r.Context[2].Output.Display()}, nil
	}), Tools: []lune.Tool{{Definition: lune.Definition{Name: "write", Parallel: true, Access: lune.Write}, Run: lune.TextTool(func(ctx context.Context, in string) (string, error) {
		if calls.Add(1) == 2 {
			close(both)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-both:
		}
		if failStore {
			if in == "b" {
				select {
				case <-fault.failed:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
		} else if in == "a" {
			return "", errors.New("lost receipt")
		}
		return "ok", nil
	})}}}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Run(ctx, "hello"); err == nil {
		t.Fatal("missing error")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = lune.OpenSession(ctx, s.ID(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := s.Snapshot(ctx)
	if err != nil || !cp.State.Receipts["b"].Completed {
		t.Fatal(cp, err)
	}
	if _, err = continueSession(ctx, s, nil); !errors.Is(err, lune.ErrUnknownOutcome) {
		t.Fatal(err)
	}
	if err = s.Resolve(ctx, "b", lune.TextContent("duplicate")); err == nil {
		t.Fatal("accepted completed sibling")
	}
	if err = s.Resolve(ctx, "a", lune.TextContent("verified")); err != nil {
		t.Fatal(err)
	}
	r, err := continueSession(ctx, s, nil)
	if err != nil || !strings.Contains(r.Answer, "verified|ok") || calls.Load() != 2 {
		t.Fatal(r, err, calls.Load())
	}
}

func TestMultiTurnAndControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ready, release := make(chan struct{}), make(chan struct{})
	cfg := lune.Config{Store: &lune.Memory{}, Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		if len(r.Context) == 1 {
			close(ready)
			select {
			case <-release:
			case <-ctx.Done():
				return lune.Turn{}, ctx.Err()
			}
		}
		text := r.Context[len(r.Context)-1].User.Display()
		r.Delta(text)
		return lune.Turn{Text: text}, nil
	})}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var deltas []string
	unsub := s.Subscribe(func(e lune.Event) {
		if e.Kind == "delta" {
			deltas = append(deltas, e.Delta)
		}
	})
	e, err := s.Start(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err = s.Start(ctx, "busy"); !errors.Is(err, lune.ErrBusy) {
		t.Fatal(err)
	}
	if err = e.FollowUp(ctx, "later"); err != nil {
		t.Fatal(err)
	}
	if err = e.Steer(ctx, "now"); err != nil {
		t.Fatal(err)
	}
	close(release)
	r, err := e.Wait(ctx)
	if err != nil || r.Answer != "later" || strings.Join(deltas, ",") != "first,now,later" {
		t.Fatal(r, err, deltas)
	}
	unsub()
	fork, err := s.Fork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r, err = s.Run(ctx, "second")
	if err != nil || r.Answer != "second" || len(r.Final.History) != 8 {
		t.Fatal(r, err)
	}
	r, err = fork.Run(ctx, "fork")
	if err != nil || r.Answer != "fork" || len(r.Final.History) != 8 {
		t.Fatal(r, err)
	}
	cfg.Instructions = "new"
	if _, err := lune.OpenSession(ctx, s.ID(), cfg); err == nil {
		t.Fatal("instruction change accepted")
	}
}

func TestDefaultReplacement(t *testing.T) {
	ctx := t.Context()
	def := lune.Definition{Name: "upper", Access: lune.Write}
	cfg := lune.Config{Authorize: allowTestTool, Model: lune.ModelFunc(model), Defaults: []lune.Tool{{Definition: def, Run: lune.TextTool(func(context.Context, string) (string, error) { return "default", nil })}}}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Run(ctx, "first")
	if err != nil || r.Answer != "default" {
		t.Fatal(r, err)
	}
	cfg.Tools = []lune.Tool{{Definition: def, Run: lune.TextTool(func(context.Context, string) (string, error) { return "", errors.New("failed override") })}}
	s, err = lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Run(ctx, "second"); err == nil || err.Error() != "failed override" {
		t.Fatal(err)
	}
	cfg.Authorize = allowUpper
	s, err = lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = s.Run(ctx, "third"); err != nil || r.Answer != "Error: permission denied." {
		t.Fatal(r, err)
	}
}

func TestResumeSteeringAndMedia(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ready := make(chan struct{})
	var attempts atomic.Int32
	s, err := lune.NewSession(lune.Config{Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		if attempts.Add(1) == 1 {
			close(ready)
			<-ctx.Done()
			return lune.Turn{}, ctx.Err()
		}
		if len(r.Context) != 2 || r.Context[0].User[1].Media.Data[0] != 1 || r.Context[1].User.Display() != "next" {
			return lune.Turn{}, errors.New("first resumed request lost input")
		}
		return lune.Turn{Text: "ok"}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	input := lune.Content{lune.Text("media"), lune.Binary("image/png", []byte{1})}
	e, err := s.StartContent(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	input[1].Media.Data[0] = 2
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := e.Steer(ctx, "next"); err != nil {
		t.Fatal(err)
	}
	e.Interrupt()
	if _, err := e.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cp, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, id := cp.State.Identity()
	for _, stale := range []struct {
		id       string
		revision uint64
	}{{id, cp.Revision - 1}, {id, cp.Revision + 1}, {"other", cp.Revision}, {"", cp.Revision}, {id, 0}} {
		if _, err = s.ContinueAt(ctx, stale.id, stale.revision, nil); !errors.Is(err, lune.ErrCheckpointConflict) {
			t.Fatalf("stale continuation: %v", err)
		}
	}
	if attempts.Load() != 1 {
		t.Fatal("stale continuation called the model")
	}
	e, err = s.ContinueAt(ctx, id, cp.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Wait(ctx)
	if err != nil || r.Answer != "ok" {
		t.Fatal(r, err)
	}
}

func allowTestTool(ctx context.Context, _ lune.Definition, _ lune.Call) (context.Context, error) {
	return ctx, ctx.Err()
}

func TestRejectRepeatedCallAcrossSteps(t *testing.T) {
	var calls int
	s, err := lune.NewSession(lune.Config{Authorize: allowTestTool, Model: lune.ModelFunc(func(context.Context, lune.Request) (lune.Turn, error) {
		return lune.Turn{Calls: []lune.Call{{ID: "same", Name: "effect"}}}, nil
	}), Tools: []lune.Tool{{Definition: lune.Definition{Name: "effect", Access: lune.Write}, Run: lune.TextTool(func(context.Context, string) (string, error) { calls++; return "ok", nil })}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "once"); err == nil || calls != 1 {
		t.Fatalf("calls=%d error=%v", calls, err)
	}
}

func TestAuthorizationRequiredBeforeDispatch(t *testing.T) {
	cfg := lune.Config{Model: lune.ModelFunc(model), Tools: []lune.Tool{{Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(context.Context, string) (string, error) {
		panic("denied tool ran")
	})}}}
	if _, err := lune.NewSession(cfg); err == nil {
		t.Fatal("accepted tool without policy")
	}
	cfg.Authorize = func(context.Context, lune.Definition, lune.Call) (context.Context, error) { return nil, nil }
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "deny"); err == nil {
		t.Fatal("accepted missing authorization context")
	}
	cp, err := s.Snapshot(t.Context())
	if err != nil || len(cp.State.Receipts) != 0 {
		t.Fatalf("denial recorded an attempted tool: %v", err)
	}
}

// failNextWrite rejects exactly one commit without changing the persisted row.
type failNextWrite struct {
	lune.Memory
	fail atomic.Bool
}

var errWriteRejected = errors.New("checkpoint rejected")

func (s *failNextWrite) SaveCheckpoint(ctx context.Context, rec lune.Record, reply *lune.ResumeInput) error {
	if s.fail.Swap(false) {
		return errWriteRejected
	}
	return s.Memory.SaveCheckpoint(ctx, rec, reply)
}

func TestRejectedToolIntentDoesNotRun(t *testing.T) {
	store := &failNextWrite{}
	var calls int
	cfg := lune.Config{Store: store, Model: lune.ModelFunc(model), Authorize: allowUpper, Limits: lune.Limits{MaxSteps: 1}, Tools: []lune.Tool{{
		Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(context.Context, string) (string, error) { calls++; return "done", nil }),
	}}}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if r, err := s.Run(ctx, "go"); err != nil || r.Status != lune.StatusBudget {
		t.Fatalf("initial request: %s %v", r.Status, err)
	}
	store.fail.Store(true)
	if _, err := continueSession(ctx, s, nil); !errors.Is(err, errWriteRejected) || calls != 0 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	cp, err := s.Snapshot(ctx)
	if err != nil || len(cp.State.Receipts) != 0 || len(cp.State.PendingCalls) != 1 {
		t.Fatalf("pending intent: %+v %v", cp.State, err)
	}
	if _, err := continueSession(ctx, s, nil); err != nil || calls != 1 {
		t.Fatalf("retry calls=%d err=%v", calls, err)
	}
	if r, err := continueSession(ctx, s, nil); err != nil || calls != 1 || r.Answer != "done" {
		t.Fatalf("answer=%q calls=%d err=%v", r.Answer, calls, err)
	}
}

func TestSteeringCommitFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	store := &failNextWrite{}
	entered, release := make(chan struct{}), make(chan struct{})
	cfg := lune.Config{Store: store, Model: lune.ModelFunc(func(ctx context.Context, r lune.Request) (lune.Turn, error) {
		if len(r.Context) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return lune.Turn{}, ctx.Err()
			}
		}
		return lune.Turn{Text: r.Context[len(r.Context)-1].User.Display()}, nil
	})}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Start(ctx, "original")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	store.fail.Store(true)
	if err := e.Steer(ctx, "rejected"); !errors.Is(err, errWriteRejected) {
		t.Fatal(err)
	}
	if err := e.Steer(ctx, "accepted"); err != nil {
		t.Fatal(err)
	}
	store.fail.Store(true)
	close(release)
	if _, err := e.Wait(ctx); !errors.Is(err, errWriteRejected) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := lune.OpenSession(ctx, s.ID(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	r, err := continueSession(ctx, reopened, nil)
	if err != nil || r.Answer != "accepted" || r.Final == nil || len(r.Final.History) != 3 || r.Final.History[1].User.Display() != "accepted" {
		t.Fatalf("history: %+v %v", r.Final, err)
	}
}

func TestExplicitDenialConsumesBatchWithoutStartingPeers(t *testing.T) {
	ctx := t.Context()
	var runs atomic.Int32
	var requests int
	cfg := lune.Config{
		Store: &lune.Memory{}, Limits: lune.Limits{MaxParallel: 2},
		Tools: []lune.Tool{{Definition: lune.Definition{Name: "check", Parallel: true}, Run: lune.TextTool(func(context.Context, string) (string, error) { runs.Add(1); return "ran", nil })}},
		Authorize: func(ctx context.Context, _ lune.Definition, c lune.Call) (context.Context, error) {
			if c.ID == "b" {
				return nil, errors.Join(lune.ErrPermissionDenied, errors.New("private policy detail"))
			}
			return ctx, nil
		},
		Model: lune.ModelFunc(func(_ context.Context, r lune.Request) (lune.Turn, error) {
			requests++
			if requests == 1 {
				return lune.Turn{Calls: []lune.Call{{ID: "a", Name: "check"}, {ID: "b", Name: "check"}}}, nil
			}
			return lune.Turn{Text: "ok"}, nil
		}),
	}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Run(ctx, "first")
	if err != nil || result.Status != lune.StatusCompleted || runs.Load() != 0 {
		t.Fatalf("result=%v err=%v runs=%d", result, err, runs.Load())
	}
	cp, err := s.Snapshot(ctx)
	if err != nil || cp.State.HasCalls() || len(cp.State.Receipts) != 0 || len(cp.State.History) != 4 {
		t.Fatalf("pending state after denial: %v", err)
	}
	history := cp.State.History
	if history[1].Call.ID != "a" || !strings.Contains(history[1].Output.Display(), "Skipped") || history[2].Call.ID != "b" || history[2].Output.Display() != "Error: permission denied." {
		t.Fatalf("history: %+v", history)
	}
	reopened, err := lune.OpenSession(ctx, s.ID(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Run(ctx, "next"); err != nil {
		t.Fatal(err)
	}
}

func TestTransientAuthorizationFailureCanResume(t *testing.T) {
	ctx := t.Context()
	attempts := 0
	failure := errors.New("policy unavailable")
	s, err := lune.NewSession(lune.Config{Model: lune.ModelFunc(model), Authorize: func(ctx context.Context, _ lune.Definition, _ lune.Call) (context.Context, error) {
		attempts++
		if attempts == 1 {
			return nil, failure
		}
		return ctx, nil
	}, Tools: []lune.Tool{{Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(context.Context, string) (string, error) { return "ran", nil })}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "first"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	result, err := continueSession(ctx, s, nil)
	if err != nil || result.Answer != "ran" || attempts != 2 {
		t.Fatalf("resume: %v %v", result, err)
	}
}

func TestTypedCheckpointAcknowledgesOnlySuccessfulWrites(t *testing.T) {
	ctx := t.Context()
	store := &lune.Memory{}
	var cp lune.Checkpoint[lune.Conversation]
	cp.State.SessionID, cp.State.ExecutionID = "s", "e"
	failure := errors.New("write failed")
	attempts := 0
	writer := lune.Checkpoints[lune.Conversation]{Store: store, Write: func(ctx context.Context, record lune.Record, next lune.Checkpoint[lune.Conversation], reply *lune.ResumeInput) error {
		attempts++
		if record.Revision != 1 || next.Revision != 1 || record.Payload != nil || record.RunID != "s" || record.ExecutionID != "e" || reply != nil {
			t.Fatal("invalid typed write")
		}
		if attempts == 1 {
			return failure
		}
		var err error
		record.Payload, err = json.Marshal(next)
		if err != nil {
			return err
		}
		return store.SaveCheckpoint(ctx, record, reply)
	}}
	if err := writer.Save(ctx, &cp); !errors.Is(err, failure) || cp.Revision != 0 {
		t.Fatalf("failed write advanced revision: %d, %v", cp.Revision, err)
	}
	if err := writer.Save(ctx, &cp); err != nil || cp.Revision != 1 {
		t.Fatalf("retry: %d, %v", cp.Revision, err)
	}
	if loaded, err := writer.Load(ctx, "s"); err != nil || loaded.Revision != 1 {
		t.Fatalf("reload: %d, %v", loaded.Revision, err)
	}
}
