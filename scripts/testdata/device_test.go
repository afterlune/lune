// This fixture is compiled both against the copied package and as an external
// consumer. The host owns the device protocol, permission and reconciliation.
package lune_test

import (
	"context"
	"errors"
	"testing"

	"github.com/afterlune/lune"
)

func TestIndependentDeviceHost(t *testing.T) {
	const capture lune.Access = 101
	const input = `{"channel":2}`
	for _, scenario := range []string{"capture", "deny", "lost receipt"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			samples := lune.Content{lune.Binary("application/x-scope-samples", []byte{0, 255, 0, 7})}
			var calls int
			cfg := lune.Config{
				Store: &lune.Memory{},
				Authorize: func(ctx context.Context, d lune.Definition, c lune.Call) (context.Context, error) {
					if d.Name != "capture" || d.Access != capture || c.Input != input || scenario == "deny" {
						return nil, lune.ErrPermissionDenied
					}
					return ctx, nil
				},
				Tools: []lune.Tool{{
					Definition: lune.Definition{Name: "capture", Access: capture, Schema: `{"type":"object","properties":{"channel":{"type":"integer"}}}`},
					Run: func(ctx context.Context, arg string) (lune.Content, error) {
						calls++
						if lune.Invocation(ctx).ID != "sample-1" || arg != input {
							return nil, errors.New("wrong instrument request")
						}
						if scenario == "lost receipt" {
							return nil, errors.New("instrument disconnected")
						}
						return samples, nil
					},
				}},
				Model: lune.ModelFunc(func(_ context.Context, r lune.Request) (lune.Turn, error) {
					if len(r.Tools) != 1 || r.Tools[0].Access != capture {
						return lune.Turn{}, errors.New("unexpected device catalog")
					}
					last := r.Context[len(r.Context)-1]
					if last.Output == nil {
						return lune.Turn{Calls: []lune.Call{{ID: "sample-1", Name: "capture", Input: input}}}, nil
					}
					want := samples
					switch scenario {
					case "deny":
						want = lune.TextContent("Error: permission denied.")
					case "lost receipt":
						want = append(lune.Content{lune.Text("Host-supplied result: ")}, samples...)
					}
					if !last.Output.Equal(want) {
						return lune.Turn{}, errors.New("incorrect device result")
					}
					return lune.Turn{Text: "observed"}, nil
				}),
			}
			s, err := lune.NewSession(cfg)
			if err != nil {
				t.Fatal(err)
			}
			result, err := s.Run(ctx, "sample channel two")
			if scenario == "lost receipt" {
				if err == nil {
					t.Fatal("expected device interruption")
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				s, err = lune.OpenSession(ctx, s.ID(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				resume := func() (lune.Result[lune.Conversation], error) {
					e, err := s.Resume(ctx)
					if err != nil {
						t.Fatal(err)
					}
					return e.Wait(ctx)
				}
				if _, err = resume(); !errors.Is(err, lune.ErrUnknownOutcome) || calls != 1 {
					t.Fatalf("unsafe replay: calls=%d err=%v", calls, err)
				}
				if err = s.Resolve(ctx, "sample-1", samples); err != nil {
					t.Fatal(err)
				}
				result, err = resume()
			}
			defer s.Close()
			wantCalls := 1
			if scenario == "deny" {
				wantCalls = 0
			}
			if err != nil || result.Status != lune.StatusCompleted || result.Answer != "observed" || calls != wantCalls {
				t.Fatalf("status=%s calls=%d err=%v", result.Status, calls, err)
			}
		})
	}
}

type inspection struct {
	Approved bool
	Pending  bool
	Samples  int
}

func (inspection) Identity() (string, string) { return "scope", "inspection-1" }
func (i inspection) HasCalls() bool           { return i.Pending }

// The steps use no language model or predefined conversation state.
func TestIndependentDecisionLoop(t *testing.T) {
	ctx := t.Context()
	loop := lune.Loop[inspection]{
		ID: "scope", Checkpoints: lune.Checkpoints[inspection]{Store: &lune.Memory{}},
		Model: func(_ context.Context, cp lune.Checkpoint[inspection]) (lune.StepResult[inspection], error) {
			s := cp.State
			if !s.Approved {
				return lune.StepResult[inspection]{State: s, Wait: "operator"}, nil
			}
			s.Pending = s.Samples < 3
			return lune.StepResult[inspection]{State: s, Completed: !s.Pending}, nil
		},
		Tools: func(_ context.Context, cp *lune.Checkpoint[inspection], _ lune.Checkpoints[inspection]) (lune.StepResult[inspection], error) {
			s := cp.State
			s.Samples++
			s.Pending = false
			return lune.StepResult[inspection]{State: s}, nil
		},
		ApplyReply: func(cp *lune.Checkpoint[inspection], payload []byte) error {
			cp.State.Approved = string(payload) == "confirmed"
			return nil
		},
	}
	s, err := loop.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.StartState(ctx, inspection{})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.Wait(ctx); err != nil || r.Status != lune.StatusWaiting {
		t.Fatal(r.Status, err)
	}
	cp, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cp.State.Samples != 0 {
		t.Fatal("sampled before approval")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = loop.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reply := &lune.ResumeInput{RunID: "scope", InvocationID: cp.WaitOwner, CallID: cp.WaitID(), Payload: []byte("confirmed")}
	e, err = s.ContinueAt(ctx, "inspection-1", cp.Revision, reply)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := e.Wait(ctx); err != nil || r.Status != lune.StatusCompleted || r.Final == nil || r.Final.Samples != 3 {
		t.Fatal(r.Status, err)
	}
	if _, err = s.ContinueAt(ctx, "inspection-1", cp.Revision, reply); err == nil {
		t.Fatal("replayed stale approval")
	}
}

// A device-specific step stays in the store while its owner is unreachable.
// Reopening the host or receiving an unrelated reply cannot run it locally.
func TestOfflineDeviceRetainsExactWait(t *testing.T) {
	ctx := t.Context()
	dispatched := 0
	engine := lune.Loop[inspection]{
		ID: "scope", Checkpoints: lune.Checkpoints[inspection]{Store: &lune.Memory{}},
		Model: func(_ context.Context, cp lune.Checkpoint[inspection]) (lune.StepResult[inspection], error) {
			s := cp.State
			s.Pending = s.Samples == 0
			return lune.StepResult[inspection]{State: s, Completed: !s.Pending}, nil
		},
		Tools: func(_ context.Context, cp *lune.Checkpoint[inspection], _ lune.Checkpoints[inspection]) (lune.StepResult[inspection], error) {
			dispatched++
			return lune.StepResult[inspection]{State: cp.State, Wait: "instrument"}, nil
		},
		ApplyReply: func(cp *lune.Checkpoint[inspection], payload []byte) error {
			if cp.Wait != "instrument" || string(payload) != "remote sample" {
				return errors.New("invalid measurement")
			}
			cp.State.Pending = false
			cp.State.Samples++
			return nil
		},
	}
	s, err := engine.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.StartState(ctx, inspection{})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := job.Wait(ctx); err != nil || result.Status != lune.StatusWaiting {
		t.Fatal(result.Status, err)
	}
	saved, err := s.Snapshot(ctx)
	if err != nil || saved.Wait != "instrument" {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = engine.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	resume := func(reply *lune.ResumeInput) (lune.Result[inspection], error) {
		job, err := s.ContinueAt(ctx, "inspection-1", saved.Revision, reply)
		if err != nil {
			return lune.Result[inspection]{}, err
		}
		return job.Wait(ctx)
	}
	if r, err := resume(nil); err != nil || r.Status != lune.StatusWaiting {
		t.Fatal("offline wait lost", err)
	}
	reply := &lune.ResumeInput{RunID: "other", InvocationID: saved.WaitOwner, CallID: saved.WaitID(), Payload: []byte("remote sample")}
	if _, err := resume(reply); err == nil {
		t.Fatal("foreign reply consumed wait")
	}
	after, err := s.Snapshot(ctx)
	if err != nil || after.Revision != saved.Revision || !after.State.Pending || after.State.Samples != 0 || dispatched != 1 {
		t.Fatal("offline invocation replayed", err)
	}
	reply.RunID = "scope"
	result, err := resume(reply)
	if err != nil || result.Status != lune.StatusCompleted || result.Final == nil || result.Final.Samples != 1 || dispatched != 1 {
		t.Fatal("device reply applied incorrectly", err)
	}
	if _, err = resume(reply); !errors.Is(err, lune.ErrCheckpointConflict) {
		t.Fatal("stale device receipt accepted", err)
	}
}
