package agentloop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// Both adapters resume the same five-call reply. A later sibling finished
// out of order, another receipt is only in the durable store, and a user
// denies the first outstanding call. Neither scheduler may discard a result.
func TestBatchDenialContract(t *testing.T) {
	for _, limit := range []int{1, 2, 5} {
		for _, start := range []int{0, 1} {
			t.Run(fmt.Sprintf("limit-%d/start-%d", limit, start), func(t *testing.T) {
				ids := []string{"prefix", "gap", "joined", "durable", "later"}
				denied := ids[start]
				var calls []lune.Call
				var hostCalls []model.OutputFunctionCall
				for _, id := range ids {
					calls = append(calls, lune.Call{ID: id, Name: "read_file", Input: "{}"})
					hostCalls = append(hostCalls, streamReadCall(id))
				}
				store := &lune.Memory{}
				cfg := lune.Config{Model: lune.ModelFunc(func(context.Context, lune.Request) (lune.Turn, error) {
					return lune.Turn{Calls: calls}, nil
				}), Tools: []lune.Tool{{Definition: lune.Definition{Name: "read_file", Parallel: true}, Run: lune.TextTool(func(context.Context, string) (string, error) { return "", errors.New("unexpected dispatch") })}},
					Authorize: func(ctx context.Context, _ lune.Definition, c lune.Call) (context.Context, error) {
						if c.ID == denied {
							return nil, lune.ErrPermissionDenied
						}
						return ctx, nil
					}, Store: store, Limits: lune.Limits{MaxParallel: limit, MaxSteps: 1}}
				session, err := lune.NewSession(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = session.Run(t.Context(), "inspect"); err != nil {
					t.Fatal(err)
				}
				cp, err := session.Snapshot(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				cp.State.PendingIndex = start
				cp.State.Receipts = map[string]lune.Receipt{}
				for _, id := range ids[2:4] {
					cp.State.Receipts[id] = lune.Receipt{Completed: true, Output: lune.TextContent(id)}
				}
				if err = (lune.Checkpoints[lune.Conversation]{Store: store}).Save(t.Context(), &cp); err != nil {
					t.Fatal(err)
				}
				reopened, err := lune.OpenSession(t.Context(), session.ID(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				exec, err := reopened.Resume(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if _, err = exec.Wait(t.Context()); err != nil {
					t.Fatal(err)
				}
				cp, err = reopened.Snapshot(t.Context())
				if err != nil || cp.State.HasCalls() {
					t.Fatal("portable batch not settled", err)
				}
				lookup := func(_ context.Context, c model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error) {
					return model.InputFunctionCallOutput{CallID: c.CallID, Output: model.NewToolOutputText(c.CallID)}, c.CallID == "durable", nil
				}
				agent, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{SettledOutput: lookup})
				if err != nil {
					t.Fatal(err)
				}
				var state State
				state.Execution.MaxConcurrency = limit
				state.PendingCalls, state.PendingIndex = hostCalls, start
				state.PendingBatchOutputs = map[int]model.InputFunctionCallOutput{2: {CallID: "joined", Output: model.NewToolOutputText("joined")}}
				state.PendingApproval = &PendingToolApproval{Tool: hostCalls[start].Name, CallID: denied}
				state.ApprovalDecision = publictool.ApprovalDeny
				step, err := agent.executeTool(t.Context(), state)
				if err != nil || step.State.HasCalls() {
					t.Fatal("host batch not settled", err)
				}
				var portable, host []string
				classify := func(id, text string) string {
					if strings.HasPrefix(text, "Skipped") {
						return id + "=skipped"
					}
					if strings.Contains(text, "permission denied") {
						return id + "=denied"
					}
					return id + "=" + text
				}
				for _, entry := range cp.State.History {
					if entry.Call.ID != "" {
						portable = append(portable, classify(entry.Call.ID, entry.Output.Display()))
					}
				}
				for _, item := range step.State.Transcript.Items {
					out := item.(model.InputFunctionCallOutput)
					host = append(host, classify(out.CallID, *out.Output.Text))
				}
				want := []string{denied + "=denied"}
				if start == 0 {
					want = append(want, "gap=skipped")
				}
				want = append(want, "joined=joined", "durable=durable", "later=skipped")
				if !slices.Equal(portable, want) || !slices.Equal(host, want) {
					t.Fatalf("want %v, portable %v, host %v", want, portable, host)
				}
			})
		}
	}
}
