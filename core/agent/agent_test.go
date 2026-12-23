package agent_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/agent"
)

func model(_ context.Context, r agent.Request) (agent.Turn, error) {
	last := r.Context[len(r.Context)-1]
	if last.Output != nil {
		return agent.Turn{Text: last.Output.Display()}, nil
	}
	return agent.Turn{Calls: []agent.Call{{ID: "1", Name: "upper", Input: last.User.Display()}}}, nil
}

func ExampleNewHarness() {
	h, err := agent.NewHarness(agent.Config{Model: agent.ModelFunc(model), Tools: []agent.Tool{{
		Definition: agent.Definition{Name: "upper"}, Run: agent.TextTool(func(_ context.Context, in string) (string, error) { return strings.ToUpper(in), nil }),
	}}})
	if err != nil {
		panic(err)
	}
	result, err := h.Start(context.Background(), agent.Conversation{SessionID: "s", ExecutionID: "e", History: []agent.Entry{{User: agent.TextContent("hello")}}})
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
		cfg := agent.Config{Store: &agent.Memory{}, MaxSteps: 1, MaxOutputBytes: 4, Model: agent.ModelFunc(model), Tools: []agent.Tool{{
			Definition: agent.Definition{Name: "upper"}, Run: agent.TextTool(func(_ context.Context, in string) (string, error) {
				calls++
				if fail {
					return "", errors.New("lost receipt")
				}
				return "中文", nil
			}),
		}}}
		h, err := agent.NewHarness(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r, err := h.Start(ctx, agent.Conversation{SessionID: "s", ExecutionID: "e", History: []agent.Entry{{User: agent.TextContent("hello")}}})
		if err != nil || r.Status != agent.StatusBudget || calls != 0 {
			t.Fatal(r, err, calls)
		}
		h, err = agent.NewHarness(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.Resume(ctx, "s", &agent.ResumeInput{}); err == nil {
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
			if !errors.Is(err, agent.ErrUnknownOutcome) {
				t.Fatal(err)
			}
		} else if err != nil || r.Final.Answer != "中" {
			t.Fatal(r, err)
		}
	}
}

func TestDispatchBarrier(t *testing.T) {
	ready := make(chan struct{})
	out := agent.Dispatch(context.Background(), 4, 2, func(i int) bool { return i != 2 }, func(i int) (int, error) {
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
	c := agent.Content{agent.Text("a"), agent.Binary("image/png", []byte{1}), agent.Text("b")}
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
	h := agent.Harness[agent.Conversation]{Session: agent.Session[agent.Conversation]{Store: &agent.Memory{}},
		Model: func(_ context.Context, cp agent.Checkpoint[agent.Conversation]) (agent.StepResult[agent.Conversation], error) {
			r := agent.StepResult[agent.Conversation]{State: cp.State}
			if cp.State.Answer == "" {
				r.Wait = "question"
			} else {
				r.Completed = true
			}
			return r, nil
		},
		Tools: func(context.Context, *agent.Checkpoint[agent.Conversation], agent.Session[agent.Conversation]) (agent.StepResult[agent.Conversation], error) {
			panic("unexpected tool call")
		},
		ApplyReply: func(cp *agent.Checkpoint[agent.Conversation], b []byte) error {
			cp.State.Answer = string(b)
			return nil
		},
	}
	s := agent.Conversation{SessionID: "s", ExecutionID: "e"}
	r, err := h.Start(ctx, s)
	if err != nil || r.Status != agent.StatusWaiting {
		t.Fatal(r, err)
	}
	stale, err := h.Session.Load(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	reply := &agent.ResumeInput{RunID: "s", InvocationID: "other", CallID: stale.WaitID(), Payload: []byte("yes")}
	if _, err := h.Resume(ctx, "s", reply); err == nil {
		t.Fatal("foreign execution accepted")
	}
	reply.InvocationID = stale.WaitOwner
	r, err = h.Resume(ctx, "s", reply)
	if err != nil || r.Status != agent.StatusCompleted || r.Final.Answer != "yes" {
		t.Fatal(r, err)
	}
	if _, err := h.Resume(ctx, "s", reply); err == nil {
		t.Fatal("duplicate answer accepted")
	}
	if err := h.Session.Save(ctx, &stale); !errors.Is(err, agent.ErrCheckpointConflict) {
		t.Fatal(err)
	}
}

func TestCancelledDispatchJoins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := agent.Dispatch(ctx, 3, 1, func(int) bool { return true }, func(i int) (int, error) {
		cancel()
		return i, ctx.Err()
	})
	if len(out) != 1 || !errors.Is(out[0].Err, context.Canceled) {
		t.Fatal(out)
	}
}
