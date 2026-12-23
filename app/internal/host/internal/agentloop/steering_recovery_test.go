package agentloop

import (
	"context"
	"testing"

	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/internal/model"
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
			} else if next.Wait != ExternalWaitContinuation || next.State.PendingExternalWait.WaitID != "command" {
				t.Fatal("skipped finalization hook")
			}
		})
	}
}
