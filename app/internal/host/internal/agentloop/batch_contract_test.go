package agentloop

import (
	"context"
	"encoding/json"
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
				state.PendingReceipts = map[int]ToolReceipt{2: {CallID: "joined", Output: model.NewToolOutputText("joined")}}
				state.PendingApproval = &PendingToolApproval{Tool: hostCalls[start].Name, CallID: denied}
				state.ApprovalDecision = publictool.ApprovalDeny
				step, err := agent.resumeBatch(t.Context(), state)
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

func TestRestoreReceiptsBeforeInstructionChecks(t *testing.T) {
	for _, mode := range []string{"changed", "failed", "suspended", "approved"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := newTestStore()
			calls := []model.OutputFunctionCall{streamReadCall("first"), streamReadCall("later")}
			state := State{RunID: "run", ExecutionID: "exec", AgentID: "lead", InvocationScope: "exec",
				Batch: lune.Batch[model.OutputFunctionCall]{PendingCalls: calls}}
			if mode == "approved" {
				state.PendingApproval = &PendingToolApproval{CallID: "first", Tool: calls[0].Name}
				state.ApprovalDecision = publictool.ApprovalAllowOnce
			}
			cp := Checkpoint{StepResult: StepResult{State: state}}
			if err := store.Save(ctx, &cp); err != nil {
				t.Fatal(err)
			}
			var checked []string
			agent, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{
				Execution: ExecutionOptions{MaxSteps: 1},
				SettledOutput: func(ctx context.Context, c model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error) {
					if c.CallID == "first" && mode == "suspended" {
						return model.InputFunctionCallOutput{}, false, &publictool.SuspendError{Kind: "question", WaitID: "persisted"}
					}
					done := c.CallID == "later" || mode == "approved"
					return model.InputFunctionCallOutput{CallID: c.CallID, Output: model.NewToolOutputText("saved-" + c.CallID)}, done, nil
				},
				ProjectInstructionsForTool: func(_ context.Context, _ State, c model.OutputFunctionCall) ([]ProjectInstruction, error) {
					checked = append(checked, c.CallID)
					if mode == "failed" {
						return nil, errors.New("unreadable")
					}
					return []ProjectInstruction{{Path: "sub/AGENTS.md", Content: "new rule"}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := agent.Recover(ctx, "run", nil, store, Options{}); err != nil {
				t.Fatal(err)
			}
			after, err := store.Load(ctx, "run")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "suspended" {
				if after.Wait != ExternalWaitContinuation || after.State.PendingExternalWait == nil || after.State.PendingExternalWait.WaitID != "persisted" || len(checked) > 0 {
					t.Fatal("lost suspended call")
				}
				return
			}
			if mode == "approved" {
				if len(checked) > 0 || after.State.ApprovalDecision != "" || after.State.PendingApproval != nil {
					t.Fatal("approval was reused")
				}
			} else if !slices.Equal(checked, []string{"first"}) {
				t.Fatalf("preflight included a settled call: %v", checked)
			}
			items := after.State.Transcript.Items
			if len(items) != 2 {
				t.Fatalf("got %d items", len(items))
			}
			saved := items[1].(model.InputFunctionCallOutput)
			if saved.Output.Text == nil || *saved.Output.Text != "saved-later" || saved.Status == model.ToolCallSkipped {
				t.Fatal("lost later result")
			}
		})
	}
}

func TestJoinedReceiptsAcrossExternalWait(t *testing.T) {
	ctx := t.Context()
	lookup := func(_ context.Context, c model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error) {
		if c.CallID == "first" || c.CallID == "last" {
			return model.InputFunctionCallOutput{}, false, &publictool.SuspendError{WaitID: c.CallID, Metadata: json.RawMessage(`{"type":"wait"}`)}
		}
		return model.InputFunctionCallOutput{CallID: c.CallID, Output: model.NewToolOutputText("joined"), Private: lune.PrivateReceipt{Key: "private", Value: "version"}, TranscriptOnly: []model.ContentPart{model.InputText{Text: "local"}}}, true, nil
	}
	a, err := NewWithOptions(&scriptedRequester{}, streamRegistry(t), AgentOptions{SettledOutput: lookup})
	if err != nil {
		t.Fatal(err)
	}
	var s State
	s.PendingCalls = []model.OutputFunctionCall{streamReadCall("first"), streamReadCall("middle"), streamReadCall("last")}
	step, err := a.resumeBatch(ctx, s)
	if err != nil || step.Wait != ExternalWaitContinuation || step.State.PendingExternalWait.WaitID != "first" {
		t.Fatal("first receipt", err)
	}
	cloned, err := cloneState(step.State)
	if err != nil {
		t.Fatal(err)
	}
	cloned.PendingReceipts[2].Suspend.Metadata[0] = '!'
	if step.State.PendingReceipts[2].Suspend.Metadata[0] == '!' {
		t.Fatal("suspend metadata aliased")
	}
	rekeyed := RekeyForkState(step.State, "fork", "fork")
	if rekeyed.PendingReceipts[1].Private.Key != "" || step.State.PendingReceipts[1].Private.Key == "" {
		t.Fatal("private observations crossed a fork")
	}
	s, err = cloneJSON(step.State)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate restart immediately after consuming the reply, before the
	// next tool step. Both siblings still have their original batch slots.
	consume := func(state State, id string) State {
		t.Helper()
		cp := Checkpoint{State: state, Wait: ExternalWaitContinuation}
		if err := a.applyReply(ctx, &cp, mustMarshal(t, ExternalWaitResponse{WaitID: id, Output: "answer"})); err != nil {
			t.Fatal(err)
		}
		restored, err := cloneJSON(cp.State)
		if err != nil {
			t.Fatal(err)
		}
		return restored
	}
	s = consume(s, "first")
	step, err = a.resumeBatch(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if step.Wait == "" {
		step, err = a.executeTool(ctx, step.State)
	}
	if err != nil || step.Wait != ExternalWaitContinuation || step.State.PendingExternalWait.WaitID != "last" {
		t.Fatal("second receipt", err)
	}
	s = step.State
	if len(s.Transcript.Items) != 3 || !s.Transcript.Items[2].(model.InputMessage).DisplayOnly || len(s.History.Items) != 2 || s.Private.Values["private"] != "version" {
		t.Fatal("joined receipt lost content")
	}
	s = consume(s, "last")
	step, err = a.resumeBatch(ctx, s)
	if err != nil || step.State.HasCalls() || len(step.State.History.Items) != 3 || len(step.State.PendingReceipts) != 0 {
		t.Fatal("batch did not drain", err)
	}
}

func TestOnlyDeliveredBatchMayPublishObservations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newest *model.ToolOutput
		want   bool
	}{
		{"fresh", ptrBatchOutput(model.NewToolOutputText("full")), true},
		{"substituted", ptrBatchOutput(model.NewToolOutputText("summary")), false},
		{"media", ptrBatchOutput(model.NewToolOutputParts(model.InputText{Text: "full"})), false},
		{"omitted", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s State
			s.Private.Record("a", lune.PrivateReceipt{Key: "file", Value: "fresh"}.AfterText("full"))
			in := model.NewResponseInputItems(
				model.InputFunctionCall{CallID: "a", Name: "read_file"},
				model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText("full")},
				model.UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","name":"read_file","call_id":"a","arguments":"{}"}`)},
			)
			if tc.newest != nil {
				in.Items = append(in.Items, model.InputFunctionCallOutput{CallID: "a", Output: *tc.newest})
			}
			in.Items = append(in.Items, model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("context")}, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("steer")})
			s.confirmDeliveries(in)
			if len(s.Private.Pending) != 0 || (s.Private.Values["file"] == "fresh") != tc.want {
				t.Fatal(s.Private)
			}
		})
	}
}

func ptrBatchOutput(out model.ToolOutput) *model.ToolOutput { return &out }
