package lune_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune"
)

func model(_ context.Context, r lune.Request) (lune.Turn, error) {
	last := r.Context[len(r.Context)-1]
	if last.Output != nil {
		return lune.Turn{Text: last.Output.Display()}, nil
	}
	return lune.Turn{Calls: []lune.Call{{ID: "1", Name: "upper", Input: last.User.Display()}}}, nil
}

func allowUpper(ctx context.Context, d lune.Definition, _ lune.Call) (context.Context, error) {
	if d.Name != "upper" || d.Access != lune.Read {
		return nil, lune.ErrPermissionDenied
	}
	return ctx, ctx.Err()
}

func ExampleNewSession() {
	h, err := lune.NewSession(lune.Config{Authorize: allowUpper, Model: lune.ModelFunc(model), Tools: []lune.Tool{{
		Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(_ context.Context, in string) (string, error) { return strings.ToUpper(in), nil }),
	}}})
	if err != nil {
		panic(err)
	}
	result, err := h.Run(context.Background(), "hello")
	if err != nil {
		panic(err)
	}
	fmt.Println(result.Final.Answer)
	// Output: HELLO
}

func TestResume(t *testing.T) {
	for _, fail := range []bool{true, false} {
		ctx := context.Background()
		calls := 0
		cfg := lune.Config{Authorize: allowUpper, Store: &lune.Memory{}, Limits: lune.Limits{MaxSteps: 1, MaxOutputBytes: 4}, Model: lune.ModelFunc(model), Tools: []lune.Tool{{
			Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(_ context.Context, in string) (string, error) {
				calls++
				if fail {
					return "", errors.New("lost receipt")
				}
				return "中文", nil
			}),
		}}}
		h, err := lune.NewSession(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r, err := h.Run(ctx, "hello")
		if err != nil || r.Status != lune.StatusBudget || calls != 0 {
			t.Fatal(r, err, calls)
		}
		h, err = lune.OpenSession(ctx, h.ID(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = continueSession(ctx, h, &lune.ResumeInput{}); err == nil {
			t.Fatal("unexpected reply accepted")
		}
		_, err = continueSession(ctx, h, nil)
		if fail != (err != nil) {
			t.Fatal(err)
		}
		r, err = continueSession(ctx, h, nil)
		if calls != 1 {
			t.Fatal(calls)
		}
		if fail {
			if !errors.Is(err, lune.ErrUnknownOutcome) {
				t.Fatal(err)
			}
		} else if err != nil || r.Final.Answer != "中" {
			t.Fatal(r, err)
		}
	}
}

func TestDispatchBarrier(t *testing.T) {
	ready := make(chan struct{})
	out := lune.Dispatch(context.Background(), 4, 2, func(i int) bool { return i != 2 }, func(i int) (int, error) {
		if i == 0 {
			<-ready
		} else {
			close(ready)
		}
		return i, nil
	})
	if len(out) != 2 || out[0].Output != 0 || out[1].Output != 1 {
		t.Fatal(out)
	}
}

func TestContent(t *testing.T) {
	c := lune.Content{lune.Text("a"), lune.Binary("image/png", []byte{1}), lune.Text("b")}
	d := c.Clone()
	if c.Validate() != nil || !d.Equal(c) {
		t.Fatal(c)
	}
	d[1].Media.Data[0] = 2
	if c.Equal(d) {
		t.Fatal("shared media")
	}
}

func TestWaitAndConsumeOnce(t *testing.T) {
	ctx := context.Background()
	settings := lune.Loop[lune.Conversation]{ID: "s", Checkpoints: lune.Checkpoints[lune.Conversation]{Store: &lune.Memory{}},
		Model: func(_ context.Context, cp lune.Checkpoint[lune.Conversation]) (lune.StepResult[lune.Conversation], error) {
			r := lune.StepResult[lune.Conversation]{State: cp.State}
			if cp.State.Answer == "" {
				r.Wait = "question"
			} else {
				r.Completed = true
			}
			return r, nil
		},
		Tools: func(context.Context, *lune.Checkpoint[lune.Conversation], lune.Checkpoints[lune.Conversation]) (lune.StepResult[lune.Conversation], error) {
			panic("unexpected tool call")
		},
		ApplyReply: func(cp *lune.Checkpoint[lune.Conversation], b []byte) error {
			cp.State.Answer = string(b)
			return nil
		},
	}
	s := lune.Conversation{SessionID: "s", ExecutionID: "e"}
	h, err := settings.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.StartState(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.Wait(ctx)
	if err != nil || r.Status != lune.StatusWaiting {
		t.Fatal(r, err)
	}
	stale, err := h.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reply := &lune.ResumeInput{RunID: "s", InvocationID: "other", CallID: stale.WaitID(), Payload: []byte("yes")}
	if _, err := continueSession(ctx, h, reply); err == nil {
		t.Fatal("foreign execution accepted")
	}
	reply.InvocationID = stale.WaitOwner
	r, err = continueSession(ctx, h, reply)
	if err != nil || r.Status != lune.StatusCompleted || r.Final.Answer != "yes" {
		t.Fatal(r, err)
	}
	if _, err := continueSession(ctx, h, reply); err == nil {
		t.Fatal("duplicate answer accepted")
	}
	if err := settings.Checkpoints.Save(ctx, &stale); !errors.Is(err, lune.ErrCheckpointConflict) {
		t.Fatal(err)
	}
}

func TestCancelledDispatchJoins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := lune.Dispatch(ctx, 3, 1, func(int) bool { return true }, func(i int) (int, error) {
		cancel()
		return i, ctx.Err()
	})
	if len(out) != 1 || !errors.Is(out[0].Err, context.Canceled) {
		t.Fatal(out)
	}
}

func continueSession(ctx context.Context, s *lune.Session[lune.Conversation], reply *lune.ResumeInput) (lune.Result[lune.Conversation], error) {
	e, err := s.Continue(ctx, reply)
	if err != nil {
		return lune.Result[lune.Conversation]{}, err
	}
	return e.Wait(ctx)
}

func TestAcceptCallIDsAtomic(t *testing.T) {
	seen := map[string]bool{"old": true}
	for _, id := range []string{"old", "new", " ", ""} {
		if _, err := lune.AcceptCallIDs(seen, []string{"new", id}); err == nil || len(seen) != 1 {
			t.Fatalf("accepted partial batch %q", id)
		}
	}
	next, err := lune.AcceptCallIDs(seen, []string{"new"})
	if err != nil || !next["old"] || !next["new"] || len(seen) != 1 {
		t.Fatal(next, err)
	}
}

func TestCallIDCanBeReusedByNewTurn(t *testing.T) {
	s, err := lune.NewSession(lune.Config{Model: lune.ModelFunc(model), Authorize: allowUpper, Tools: []lune.Tool{{Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(_ context.Context, input string) (string, error) { return strings.ToUpper(input), nil })}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"first", "second"} {
		r, err := s.Run(t.Context(), input)
		if err != nil || r.Answer != strings.ToUpper(input) {
			t.Fatalf("turn %s: %v, %q", input, err, r.Answer)
		}
	}
}

func TestSessionStepLimits(t *testing.T) {
	calls := 0
	cfg := lune.Config{Store: &lune.Memory{}, Authorize: allowUpper, Model: lune.ModelFunc(func(context.Context, lune.Request) (lune.Turn, error) {
		calls++
		if calls == 34 {
			return lune.Turn{Text: "done"}, nil
		}
		return lune.Turn{Calls: []lune.Call{{ID: fmt.Sprint(calls), Name: "upper", Input: "x"}}}, nil
	}), Tools: []lune.Tool{{Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(context.Context, string) (string, error) { return "X", nil })}}}
	s, err := lune.NewSession(cfg)
	if err != nil {
		t.Fatal(err)
	}
	result, err := s.Run(t.Context(), "go")
	if err != nil || result.Final.Answer != "done" || calls != 34 {
		t.Fatalf("calls=%d status=%v err=%v", calls, result.Status, err)
	}
	cfg.Limits.MaxSteps = -1
	if _, err := lune.NewSession(cfg); err == nil {
		t.Fatal("accepted negative step limit")
	}
}
