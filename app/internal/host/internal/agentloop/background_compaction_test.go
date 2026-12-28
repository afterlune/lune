package agentloop

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type backgroundRequester func(context.Context, model.ModelRequest) (*model.ModelResponse, error)

func (f backgroundRequester) CreateResponse(ctx context.Context, req model.ModelRequest) (*model.ModelResponse, error) {
	return f(ctx, req)
}

func backgroundHistory() *model.ResponseInput {
	return model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old question")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("old evidence ", 300))},
	)
}

func TestBackgroundCompactionOverlapsTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reg := streamRegistry(t)
	reading, summarizing := make(chan struct{}), make(chan struct{})
	reg.SetToolCallController(func(ctx context.Context, _ model.OutputFunctionCall, _ tool.ExecutionBinding, run tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		close(reading)
		select {
		case <-ctx.Done():
			return model.InputFunctionCallOutput{}, ctx.Err()
		case <-summarizing:
		}
		return run(ctx)
	})
	var summaries, requests atomic.Int32
	requester := backgroundRequester(func(ctx context.Context, req model.ModelRequest) (*model.ModelResponse, error) {
		if modelruntime.UsagePurposeFromContext(ctx) == modelruntime.UsagePurposeCompaction {
			if summaries.Add(1) != 1 {
				return nil, errors.New("duplicate summary")
			}
			close(summarizing)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-reading:
			}
			return subagentTextResponse("background handoff"), nil
		}
		if requests.Add(1) == 1 {
			resp := &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{streamReadCall("read")}}
			resp.Usage.InputTokens = 16000
			return resp, nil
		}
		if !strings.Contains(requestContextText(req), "background handoff") {
			return nil, errors.New("missing summary")
		}
		items := req.Input.Items
		call, ok := items[len(items)-2].(model.InputFunctionCall)
		output, ok2 := items[len(items)-1].(model.InputFunctionCallOutput)
		if !ok || !ok2 || call.CallID != "read" || output.CallID != call.CallID {
			return nil, errors.New("lost tool exchange")
		}
		return subagentTextResponse("done"), nil
	})
	var applied bool
	agent, err := NewWithOptions(requester, reg, AgentOptions{CompactionObserver: func(e ContextCompactionEvent) {
		if e.Stage == "completed" && e.Reason == "background" {
			applied = true
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.startTestTurn(ctx, "overlap", backgroundHistory(), model.NewResponseInputText("read"), TaskOptions{AutoCompact: true, ContextWindow: 20000}, store, Options{})
	if err != nil || result.Status != StatusCompleted || !applied || requests.Load() != 2 || summaries.Load() != 1 {
		t.Fatalf("status=%v err=%v applied=%t requests=%d summaries=%d", result.Status, err, applied, requests.Load(), summaries.Load())
	}
	if len(result.Final.Transcript.Items) < 5 || !strings.Contains(requestContextText(model.ModelRequest{Input: &result.Final.Transcript}), "old evidence") {
		t.Fatal("transcript was rewritten")
	}
}

func TestBackgroundCompactionCandidate(t *testing.T) {
	for _, scenario := range []string{"append", "stale", "binding", "reasoning", "tools", "failure", "cancel", "pending", "budget", "server", "subagent", "low", "overflow"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, finish := WithCompactionScope(t.Context())
			defer finish()
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			requester := backgroundRequester(func(ctx context.Context, _ model.ModelRequest) (*model.ModelResponse, error) {
				if calls.Add(1) == 1 {
					close(started)
					if scenario == "cancel" || scenario == "pending" || scenario == "append" {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-release:
						}
					}
					if scenario == "failure" {
						return nil, errors.New("summary failed")
					}
				}
				return subagentTextResponse("handoff"), nil
			})
			reg := streamRegistry(t)
			agent, _ := newTestAgent(requester, reg)
			history := backgroundHistory()
			history.Items = append(history.Items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")})
			req := model.ModelRequest{Input: history, Model: "test"}
			state := State{
				ContextState: ContextState{AutoCompact: true,
					ContextWindow: 20000,
					History:       *history},
			}
			state.LastRequest.InputTokens = 15000
			switch scenario {
			case "low":
				state.LastRequest.InputTokens = 12000
			case "subagent":
				return
			case "budget":
				state.Execution.TokenBudget = 500
			}
			agent.startBackgroundCompaction(ctx, state, req, 16000, scenario == "server")
			scope := ctx.Value(compactionScopeKey{}).(*compactionScope)
			switch scenario {
			case "low", "budget", "server":
				if scope.pending != nil {
					t.Fatal("ineligible request started a worker")
				}
				return
			}
			if scope.pending == nil {
				t.Fatal("missing worker")
			}
			job := scope.pending
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("summary never started")
			}
			agent.startBackgroundCompaction(ctx, state, req, 16000, false)
			if scope.pending != job {
				t.Fatal("replaced active job")
			}
			var tail []model.InputItem
			switch scenario {
			case "cancel":
				finish()
				if !errors.Is(job.err, context.Canceled) {
					t.Fatalf("worker did not cancel: %v", job.err)
				}
				return
			case "pending":
				if _, ok := agent.takeBackgroundCompaction(ctx, state, req, 15000, 16000, false); ok || scope.pending != job {
					t.Fatal("premature commit")
				}
				close(release)
			case "binding":
				state.ModelBinding = "another"
			case "reasoning":
				req.Reasoning = &model.ReasoningConfig{Effort: "high"}
			case "tools":
				req.Tools = []model.ResponseTool{model.FunctionTool{Name: "changed"}}
			case "stale":
				history.Items[0] = model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("replaced")}
			case "append":
				tail = []model.InputItem{
					model.InputFunctionCall{CallID: "audit", Name: "read_file", Arguments: "{}"},
					model.InputFunctionCallOutput{CallID: "audit", Output: model.NewToolOutputText("old rate")},
					model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("use the new rate")},
					model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("keep the waiver")},
				}
				history.Items = append(history.Items, tail...)
				close(release)
			case "overflow":
				history.Items = append(history.Items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText(strings.Repeat("huge tail ", 10000))})
			}
			<-job.done
			if scenario == "failure" {
				state.LastRequest.InputTokens = 16000
				_, _, ok, err := agent.prepareCompaction(ctx, state, req, "threshold", false)
				agent.startBackgroundCompaction(ctx, state, req, 16000, false)
				if scope.pending != nil {
					t.Fatal("failed speculation restarted in the same drive")
				}
				if !ok || err != nil || calls.Load() != 2 {
					t.Fatalf("foreground fallback: ok=%v err=%v calls=%d", ok, err, calls.Load())
				}
				return
			}
			result, ok := agent.takeBackgroundCompaction(ctx, state, req, 15000, 16000, false)
			if ok != (scenario == "append" || scenario == "pending") || scope.pending != nil {
				t.Fatalf("ok=%v err=%v", ok, job.err)
			}
			if scenario == "append" && (len(result.Items) < len(tail) || !reflect.DeepEqual(result.Items[len(result.Items)-len(tail):], tail)) {
				t.Fatal("compaction lost or reordered the in-flight tool exchange and steering inputs")
			}
		})
	}
}
