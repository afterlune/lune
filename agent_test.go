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

func ExampleNewHarness() {
	h, err := lune.NewHarness(lune.Config{Model: lune.ModelFunc(model), Tools: []lune.Tool{{
		Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(_ context.Context, in string) (string, error) { return strings.ToUpper(in), nil }),
	}}})
	if err != nil {
		panic(err)
	}
	result, err := h.Start(context.Background(), lune.Conversation{SessionID: "s", ExecutionID: "e", History: []lune.Entry{{User: lune.TextContent("hello")}}})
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
		cfg := lune.Config{Store: &lune.Memory{}, MaxSteps: 1, MaxOutputBytes: 4, Model: lune.ModelFunc(model), Tools: []lune.Tool{{
			Definition: lune.Definition{Name: "upper"}, Run: lune.TextTool(func(_ context.Context, in string) (string, error) {
				calls++
				if fail {
					return "", errors.New("lost receipt")
				}
				return "中文", nil
			}),
		}}}
		h, err := lune.NewHarness(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r, err := h.Start(ctx, lune.Conversation{SessionID: "s", ExecutionID: "e", History: []lune.Entry{{User: lune.TextContent("hello")}}})
		if err != nil || r.Status != lune.StatusBudget || calls != 0 {
			t.Fatal(r, err, calls)
		}
		h, err = lune.NewHarness(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.Resume(ctx, "s", &lune.ResumeInput{}); err == nil {
			t.Fatal("unexpected reply accepted")
		}
		_, err = h.Resume(ctx, "s", nil)
		if fail != (err != nil) {
			t.Fatal(err)
		}
		r, err = h.Resume(ctx, "s", nil)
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
	h := lune.Harness[lune.Conversation]{Session: lune.Session[lune.Conversation]{Store: &lune.Memory{}},
		Model: func(_ context.Context, cp lune.Checkpoint[lune.Conversation]) (lune.StepResult[lune.Conversation], error) {
			r := lune.StepResult[lune.Conversation]{State: cp.State}
			if cp.State.Answer == "" {
				r.Wait = "question"
			} else {
				r.Completed = true
			}
			return r, nil
		},
		Tools: func(context.Context, *lune.Checkpoint[lune.Conversation], lune.Session[lune.Conversation]) (lune.StepResult[lune.Conversation], error) {
			panic("unexpected tool call")
		},
		ApplyReply: func(cp *lune.Checkpoint[lune.Conversation], b []byte) error {
			cp.State.Answer = string(b)
			return nil
		},
	}
	s := lune.Conversation{SessionID: "s", ExecutionID: "e"}
	r, err := h.Start(ctx, s)
	if err != nil || r.Status != lune.StatusWaiting {
		t.Fatal(r, err)
	}
	stale, err := h.Session.Load(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	reply := &lune.ResumeInput{RunID: "s", InvocationID: "other", CallID: stale.WaitID(), Payload: []byte("yes")}
	if _, err := h.Resume(ctx, "s", reply); err == nil {
		t.Fatal("foreign execution accepted")
	}
	reply.InvocationID = stale.WaitOwner
	r, err = h.Resume(ctx, "s", reply)
	if err != nil || r.Status != lune.StatusCompleted || r.Final.Answer != "yes" {
		t.Fatal(r, err)
	}
	if _, err := h.Resume(ctx, "s", reply); err == nil {
		t.Fatal("duplicate answer accepted")
	}
	if err := h.Session.Save(ctx, &stale); !errors.Is(err, lune.ErrCheckpointConflict) {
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
