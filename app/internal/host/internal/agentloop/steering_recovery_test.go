package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/model"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
)

type suspendAtFinal struct{}

func (suspendAtFinal) BeforeFinalize(context.Context, ext.FinalizeInput) (ext.FinalizeDecision, error) {
	return ext.FinalizeDecision{Action: ext.FinalizeSuspend, WaitID: "command", WaitKind: "command_completion"}, nil
}

func TestCancelledSteeringAtFinalBoundary(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		name := "empty"
		if replacement {
			name = "replacement"
		}
		t.Run(name, func(t *testing.T) {
			a := &Agent{options: AgentOptions{BeforeFinalizeHooks: []ext.BeforeFinalizeHook{suspendAtFinal{}},
				LoadSteeringInputs: func(context.Context, string, bool) ([]SteeringInput, error) {
					if replacement {
						return []SteeringInput{{ExecutionID: "new"}}, nil
					}
					return nil, nil
				},
				AcknowledgeSteeringInputs: func(_ context.Context, _ string, inputs []SteeringInput) ([]SteeringInput, error) {
					if inputs[0].ExecutionID != "old" {
						t.Fatal("acknowledged replacement before checkpoint")
					}
					return nil, nil
				},
			}}
			state := State{ExecutionID: "parent", FinalResponse: &model.ModelResponse{}, SteeringFinalizing: true, PendingSteeringInputs: []SteeringInput{{ExecutionID: "old"}}}
			next, err := a.requestModel(t.Context(), "1", state)
			if err != nil || next.Completed {
				t.Fatalf("premature completion: %v", err)
			}
			if replacement {
				if len(next.State.PendingSteeringInputs) != 1 || next.State.PendingSteeringInputs[0].ExecutionID != "new" || !next.State.SteeringFinalizing {
					t.Fatal("replacement missing from next checkpoint")
				}
			} else if next.Wait != ExternalWaitContinuation || next.State.PendingExternalWait == nil || next.State.PendingExternalWait.WaitID != "command" {
				t.Fatal("skipped finalization hook")
			}
		})
	}
}

func TestReplacementSteeringSurvivesInterruptionAfterReceipt(t *testing.T) {
	ctx := t.Context()
	store := newTestStore()
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	response := func() *model.Response {
		return mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`)
	}
	requester := &scriptedRequester{responses: []*model.Response{response()}}
	a, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	old := SteeringInput{ExecutionID: "old", Input: *model.NewResponseInputText("withdrawn")}
	fresh := SteeringInput{ExecutionID: "new", Input: *model.NewResponseInputText("replacement")}
	loads := 0
	a.options.LoadSteeringInputs = func(context.Context, string, bool) ([]SteeringInput, error) {
		loads++
		if loads == 1 {
			return []SteeringInput{old}, nil
		}
		return []SteeringInput{fresh}, nil
	}
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	a.options.AcknowledgeSteeringInputs = func(_ context.Context, _ string, inputs []SteeringInput) ([]SteeringInput, error) {
		if inputs[0].ExecutionID == "old" {
			return nil, nil
		}
		cancel()
		return inputs, nil
	}
	_, err = a.startTestTurn(interrupted, "parent", nil, model.NewResponseInputText("original"), TaskOptions{ExecutionID: "turn"}, store, Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupt: %v", err)
	}
	cp, err := store.Load(ctx, "parent")
	if err != nil || len(cp.State.PendingSteeringInputs) != 1 || cp.State.PendingSteeringInputs[0].ExecutionID != "new" {
		t.Fatalf("missing durable replacement: %v", err)
	}
	replay := &scriptedRequester{responses: []*model.Response{response()}}
	resumed, err := newTestAgent(replay, registry)
	if err != nil {
		t.Fatal(err)
	}
	resumed.options.AcknowledgeSteeringInputs = func(_ context.Context, _ string, inputs []SteeringInput) ([]SteeringInput, error) {
		if len(inputs) != 1 || inputs[0].ExecutionID != "new" {
			return nil, errors.New("wrong receipt")
		}
		return []SteeringInput{fresh}, nil
	}
	result, err := resumed.Recover(ctx, "parent", nil, store, Options{})
	if err != nil || result.Status != StatusCompleted || len(replay.requests) != 1 {
		t.Fatalf("recovery: %v %v", result.Status, err)
	}
	raw, err := json.Marshal(replay.requests[0].Input)
	if err != nil || strings.Count(string(raw), "replacement") != 1 || strings.Contains(string(raw), "withdrawn") {
		t.Fatalf("replayed input: %s %v", raw, err)
	}
}
