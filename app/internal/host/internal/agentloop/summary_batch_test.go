package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/afterlune/lune/app/internal/host/internal/contextengine"
	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type largeSummaryReader struct {
	recordingTool
	reads atomic.Int32
}

func (r *largeSummaryReader) Run(context.Context, json.RawMessage) tool.Result {
	r.reads.Add(1)
	return tool.Result{Output: strings.Repeat("audit detail ", 1500)}
}

func TestParallelSummaryInAgentLoop(t *testing.T) {
	reader := &largeSummaryReader{}
	registry, err := tool.NewRegistry(toolRegistration(reader, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	requester := &scriptedRequester{responses: []*model.Response{
		{Status: "completed", Output: []model.ResponseOutputItem{streamReadCall("a"), streamReadCall("b")}},
		subagentTextResponse(`{"handoff":"first read","tool_results":{"a":"first rule"}}`),
		subagentTextResponse(`{"handoff":"both reads","tool_results":{"b":"second rule"}}`),
		subagentTextResponse("done"),
	}}
	agent, err := newTestAgent(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	// The CLI puts a developer snapshot before the first user turn. It
	// fits with the first pair and must not trigger its own summary.
	history := model.NewResponseInputItems(model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText(runtimePrefix + "audit workspace")})
	run, err := agent.startTestTurn(t.Context(), "parallel-summary", history, model.NewResponseInputText("compare rules"), TaskOptions{
		ContextWindow: 16384, ReserveOutputTokens: 2048, AutoCompact: true, AutoCompactThreshold: 0.5,
	}, newTestStore(), Options{})
	if err != nil || run.Status != StatusCompleted || run.Final == nil {
		t.Fatalf("status=%v err=%v", run.Status, err)
	}
	if run.Final.TaskError != "" || reader.reads.Load() != 2 || len(requester.requests) != 4 {
		t.Fatalf("reads=%d requests=%d error=%s", reader.reads.Load(), len(requester.requests), run.Final.TaskError)
	}
	first := string(mustMarshal(t, requester.requests[1].Input))
	if !strings.Contains(first, "audit workspace") || !strings.Contains(first, "compare rules") || !strings.Contains(first, "audit detail") {
		t.Fatal("separated the developer snapshot or instruction from the first result")
	}
	last := string(mustMarshal(t, requester.requests[3].Input))
	if strings.Contains(last, "audit detail") || !strings.Contains(last, "first rule") || !strings.Contains(last, "second rule") || !strings.Contains(last, "compare rules") {
		t.Fatal("main request lost summaries or the current instruction")
	}
	if strings.Count(string(mustMarshal(t, run.Final.Transcript)), strings.Repeat("audit detail ", 1500)) != 2 {
		t.Fatal("full tool results did not survive in the transcript")
	}
}

func TestParallelSummaryPreservesOutputPositions(t *testing.T) {
	a := model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"}
	b := model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"}
	out := func(id, text string) model.InputFunctionCallOutput {
		return model.InputFunctionCallOutput{ID: "result-" + id, CallID: id, Status: "completed", Output: model.NewToolOutputText(text)}
	}
	first, second := strings.Repeat("x", 19800), strings.Repeat("y", 19800)
	req := model.ModelRequest{Model: "demo", Instructions: "stable", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current instruction")},
		model.UnknownInputItem{Raw: mustMarshal(t, a)}, b, out("b", second), out("a", first),
	), PromptCache: &model.PromptCacheHint{Key: "route", PrefixItems: 5, ThreadID: "lead", TurnState: "state"}}
	original := string(mustMarshal(t, req.Input))
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048, Force: true}
	limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens) * 7 / 10
	seen := map[string]int{}
	count := 0
	got, err := CompactHistory(t.Context(), req, opts, func(ctx context.Context, r model.ModelRequest) (string, error) {
		count++
		if r.Instructions != req.Instructions || modelruntime.EstimateInputTokens(r) > limit {
			t.Fatal("instructions changed or batch over budget")
		}
		if r.PromptCache == nil || r.PromptCache.Key != "route" || r.PromptCache.PrefixItems != 0 || r.PromptCache.ThreadID != "" || r.PromptCache.TurnState != "" {
			t.Fatal("invalid cache routing for split request")
		}
		if count == 2 && !strings.Contains(string(mustMarshal(t, r.Input)), "handoff-1") {
			t.Fatal("missing previous handoff")
		}
		var call string
		summaries := map[string]string{}
		for _, item := range r.Input.Items {
			if id := modelruntime.FunctionCallID(item); id != "" {
				call = id
			}
			if o, ok := item.(model.InputFunctionCallOutput); ok {
				if call != o.CallID || o.Output.Text == nil || *o.Output.Text != map[string]string{"a": first, "b": second}[call] {
					t.Fatal("lost or mispaired evidence")
				}
				seen[call]++
				summaries[call] = "summary-" + call
			}
		}
		if len(summaries) != 1 {
			t.Fatal("expected one complete exchange per request")
		}
		return string(mustMarshal(t, compactionSummary{Handoff: fmt.Sprintf("handoff-%d", count), ToolResults: summaries})), nil
	})
	if err != nil || !got.Compacted || count != 2 || seen["a"] != 1 || seen["b"] != 1 {
		t.Fatalf("batches=%d seen=%v err=%v", count, seen, err)
	}
	if string(mustMarshal(t, req.Input)) != original || len(got.Items) != 6 {
		t.Fatal("original changed or compacted history incomplete")
	}
	if string(mustMarshal(t, got.Items[1:4])) != string(mustMarshal(t, req.Input.Items[:3])) {
		t.Fatal("reordered the user instruction or tool calls in model history")
	}
	for i, id := range []string{"b", "a"} {
		o, ok := got.Items[4+i].(model.InputFunctionCallOutput)
		if !ok || o.CallID != id || o.ID != "result-"+id || o.Status != "completed" || o.Output.Text == nil || *o.Output.Text != "[Tool result summary]\nsummary-"+id {
			t.Fatalf("wrong summary or metadata at %d", i)
		}
	}
}

func TestParallelSummaryReusedIDsAndMixedSizes(t *testing.T) {
	var items []model.InputItem
	for range 2 {
		items = append(items,
			model.InputReasoning{ID: "thought"},
			model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"},
			model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"},
			model.InputFunctionCall{CallID: "c", Name: "read_file", Arguments: "{}"},
			model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(strings.Repeat("a", 19800))},
			model.InputFunctionCallOutput{CallID: "c", Output: model.NewToolOutputText("short")},
			model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("b", 19800))})
	}
	targets := contextengine.SummaryTargets(items, 0, contextengine.LargeToolOutputTokens)
	original := string(mustMarshal(t, items))
	count, short := 0, 0
	summary, err := summarizeBatches(t.Context(), model.ModelRequest{}, items, CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048}, targets, func(_ context.Context, r model.ModelRequest) (string, error) {
		count++
		if _, _, err := contextengine.SummaryCuts(r.Input.Items, nil); err != nil {
			t.Fatal(err)
		}
		id := "b"
		if count%2 == 1 {
			id = "a"
		}
		if !strings.Contains(requestContextText(r), fmt.Sprintf("Requested call IDs: [%q]", id)) {
			t.Fatal("requested the wrong outputs")
		}
		hasReasoning := false
		for _, item := range r.Input.Items {
			hasReasoning = hasReasoning || modelruntime.IsReasoningItem(item)
			if out, ok := item.(model.InputFunctionCallOutput); ok && out.CallID == "c" {
				short++
			}
		}
		if hasReasoning != (id == "a") {
			t.Fatal("detached reasoning from the first pair")
		}
		return string(mustMarshal(t, compactionSummary{Handoff: "carry", ToolResults: map[string]string{id: fmt.Sprint(count)}})), nil
	})
	if err != nil || short != 2 || count != 4 || summary.ToolResults["4"] != "1" || summary.ToolResults["6"] != "2" || summary.ToolResults["11"] != "3" || summary.ToolResults["13"] != "4" || len(summary.ToolResults) != 4 {
		t.Fatalf("lost results: requests=%d short=%d summaries=%v err=%v", count, short, summary.ToolResults, err)
	}
	if original != string(mustMarshal(t, items)) {
		t.Fatal("mutated source items")
	}
}

func TestParallelSummaryBudgetBoundary(t *testing.T) {
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048}
	limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens) * 7 / 10
	items := []model.InputItem{
		model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("Keep the original workspace instructions in the summary.")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Compare the two contracts.")},
		model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"},
		model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"},
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(strings.Repeat("甲", 3200))},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText("乙")},
	}
	req := model.ModelRequest{}
	estimate := func() int64 {
		return modelruntime.EstimateInputTokens(buildSummaryRequest(req, items, false, opts.ContextWindow, opts.ReserveOutputTokens, nil))
	}
	// Each additional Han character increases this estimate by exactly one.
	padding := int(limit-estimate()) + 1
	for _, delta := range []int{0, 1} {
		items[5] = model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("乙", padding+delta))}
		if estimate() != limit+int64(delta) {
			t.Fatal("fixture missed the batch boundary")
		}
		count := 0
		_, err := summarizeBatches(t.Context(), req, items, opts, nil, func(_ context.Context, r model.ModelRequest) (string, error) {
			count++
			if modelruntime.EstimateInputTokens(r) > limit {
				t.Fatal("summary exceeded the batch limit")
			}
			if count == 1 && !strings.Contains(requestContextText(r), "Compare the two contracts.") {
				t.Fatal("spent a separate request on the developer snapshot")
			}
			return "handoff", nil
		})
		if err != nil || count != 1+delta {
			t.Fatalf("limit + %d: batches=%d err=%v", delta, count, err)
		}
	}
}

func TestParallelSummaryCountsPriorHandoff(t *testing.T) {
	a := model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"}
	b := model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"}
	// Reusing a forces a batch boundary. The second group fits on its
	// own, but no longer fits after including the previous handoff.
	items := []model.InputItem{
		a, model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText("earlier")},
		a, b,
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(strings.Repeat("a", 12800))},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("b", 12800))},
	}
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048}
	limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens) * 7 / 10
	targets := contextengine.SummaryTargets(items, 0, 2048)
	carry := strings.Repeat("old ", 2200)
	count := 0
	got, err := summarizeBatches(t.Context(), model.ModelRequest{}, items, opts, targets, func(_ context.Context, r model.ModelRequest) (string, error) {
		count++
		if modelruntime.EstimateInputTokens(r) > limit {
			t.Fatal("handoff exceeded batch limit")
		}
		switch count {
		case 1:
			return carry, nil
		case 2:
			if !strings.Contains(string(mustMarshal(t, r.Input)), strings.TrimSpace(carry)) {
				t.Fatal("dropped handoff")
			}
			return `{"handoff":"second","tool_results":{"a":"new A"}}`, nil
		default:
			return `{"handoff":"third","tool_results":{"b":"new B"}}`, nil
		}
	})
	if err != nil || count != 3 || got.ToolResults["4"] != "new A" || got.ToolResults["5"] != "new B" {
		t.Fatalf("lost a result after carrying the handoff: batches=%d error=%v", count, err)
	}
}

func TestParallelSummaryFailureIsAtomic(t *testing.T) {
	req := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("keep working")},
		model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"},
		model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"},
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(strings.Repeat("a", 19800))},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("b", 19800))},
	)}
	before := string(mustMarshal(t, req))
	for _, failure := range []error{modelruntime.ErrTokenBudgetExceeded, context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			res, err := CompactHistory(ctx, req, CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048, Force: true}, func(context.Context, model.ModelRequest) (string, error) {
				calls++
				if calls > 1 {
					return "", failure
				}
				if failure == context.Canceled {
					cancel()
				}
				return `{"handoff":"partial","tool_results":{"a":"first result"}}`, nil
			})
			if !errors.Is(err, failure) || res.Compacted || len(res.Items) > 0 || before != string(mustMarshal(t, req)) {
				t.Fatalf("partially committed on failure, err=%v", err)
			}
			if failure == context.Canceled && calls != 1 || failure != context.Canceled && calls != 2 {
				t.Fatalf("wrong calls: %d", calls)
			}
		})
	}
}

func TestParallelSummaryFragments(t *testing.T) {
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048, Force: true}
	const id = "audit"
	call := model.InputFunctionCall{CallID: id, Name: "command", Arguments: "{}"}
	limit := summaryInputLimit(opts.ContextWindow, opts.ReserveOutputTokens) * 7 / 10
	for name, body := range map[string]string{
		"long-line": strings.Repeat("汉字🌍abc", 4500),
		"audit":     strings.Repeat("first audit record\n", 1250) + "important middle\n" + strings.Repeat("second audit record\n", 1100),
	} {
		t.Run(name, func(t *testing.T) {
			req := model.ModelRequest{Instructions: "retain constraints", Input: model.NewResponseInputItems(
				model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("inspect")},
				model.UnknownInputItem{Raw: mustMarshal(t, call)},
				model.InputFunctionCallOutput{CallID: id, ID: "receipt", Status: "completed", Output: model.NewToolOutputText(body)},
			), PromptCache: &model.PromptCacheHint{Key: "route", PrefixItems: 3}}
			original := string(mustMarshal(t, req))
			var chunks, parts []string
			got, err := CompactHistory(t.Context(), req, opts, func(ctx context.Context, r model.ModelRequest) (string, error) {
				if modelruntime.EstimateInputTokens(r) > limit || r.Instructions != req.Instructions {
					t.Fatal("invalid fragment budget or instructions")
				}
				if !strings.Contains(requestContextText(r), fragmentRule) {
					return "initial context", nil
				}
				if r.PromptCache == nil || r.PromptCache.PrefixItems != 0 {
					t.Fatal("fragment claimed an unchanged cache prefix")
				}
				if strings.Contains(requestContextText(r), "inspect") != (len(chunks) == 0) {
					t.Fatal("user prompt did not travel with the first fragment")
				}
				items := r.Input.Items
				o, ok := items[len(items)-2].(model.InputFunctionCallOutput)
				if !ok || o.ID != "receipt" || o.CallID != id || modelruntime.FunctionCallID(items[len(items)-3]) != id || o.Output.Text == nil || !utf8.ValidString(*o.Output.Text) || *o.Output.Text == "" {
					t.Fatal("invalid fragment")
				}
				if len(chunks) > 0 && !strings.Contains(requestContextText(r), fmt.Sprintf("progress %d", len(chunks))) {
					t.Fatal("missing previous handoff")
				}
				chunks = append(chunks, *o.Output.Text)
				part := fmt.Sprintf("part %d", len(chunks))
				parts = append(parts, part)
				return fmt.Sprintf(`{"handoff":"progress %d","tool_results":{"audit":%q}}`, len(chunks), part), nil
			})
			if err != nil || !got.Compacted || len(chunks) < 2 || strings.Join(chunks, "") != body || string(mustMarshal(t, req)) != original {
				t.Fatalf("fragment count=%d err=%v", len(chunks), err)
			}
			out := got.Items[len(got.Items)-1].(model.InputFunctionCallOutput)
			if out.ID != "receipt" || *out.Output.Text != "[Tool result summary]\n"+strings.Join(parts, "\n") {
				t.Fatal("missing fragment summary or receipt")
			}
		})
	}
}

func TestParallelSummaryFragmentFailure(t *testing.T) {
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048, Force: true}
	body := strings.Repeat("payload ", 6500)
	req := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("inspect")},
		model.InputFunctionCall{CallID: "a", Name: "command", Arguments: "{}"},
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(body)},
	)}
	original := string(mustMarshal(t, req))
	for _, cause := range []error{context.Canceled, modelruntime.ErrTokenBudgetExceeded, nil} {
		calls := 0
		got, err := CompactHistory(t.Context(), req, opts, func(ctx context.Context, r model.ModelRequest) (string, error) {
			if !strings.Contains(requestContextText(r), fragmentRule) {
				return "context", nil
			}
			calls++
			if calls == 1 {
				return `{"handoff":"partial","tool_results":{"a":"section"}}`, nil
			}
			return `{"handoff":"missing result"}`, cause
		})
		if calls != 2 || err == nil || cause != nil && !errors.Is(err, cause) || got.Compacted || len(got.Items) > 0 || string(mustMarshal(t, req)) != original {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	}
}

func TestParallelSummaryOversizedMember(t *testing.T) {
	large := strings.Repeat("a", 46100)
	a := model.InputFunctionCall{CallID: "a", Name: "command", Arguments: "{}"}
	b := model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"}
	items := []model.InputItem{a, b, model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText("short")}, model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(large)}}
	targets := contextengine.SummaryTargets(items, 0, 4096)
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048}
	var body strings.Builder
	got, err := summarizeBatches(t.Context(), model.ModelRequest{}, items, opts, targets, func(_ context.Context, r model.ModelRequest) (string, error) {
		if _, _, err := contextengine.SummaryCuts(r.Input.Items, nil); err != nil {
			t.Fatal(err)
		}
		for _, it := range r.Input.Items {
			if out, ok := it.(model.InputFunctionCallOutput); ok && out.CallID == "a" {
				body.WriteString(*out.Output.Text)
				return `{"handoff":"ok","tool_results":{"a":"summary"}}`, nil
			}
		}
		return "short", nil
	})
	if err != nil || body.String() != large || got.ToolResults["3"] != "summary\nsummary" || len(got.ToolResults) != 1 {
		t.Fatal("fragment mapped to wrong position", err)
	}
	a.Arguments = strings.Repeat("字", 9000)
	items[0] = model.UnknownInputItem{Raw: mustMarshal(t, a)}
	if _, err = summarizeBatches(t.Context(), model.ModelRequest{}, items, opts, targets, func(context.Context, model.ModelRequest) (string, error) {
		t.Fatal("paid for a prefix before an indivisible call")
		return "", nil
	}); err == nil {
		t.Fatal("oversized call accepted")
	}
}

func TestParallelSummaryKeepsAtomicExchanges(t *testing.T) {
	first := model.InputFunctionCall{CallID: "a", Name: "read_file", Arguments: "{}"}
	second := model.InputFunctionCall{CallID: "b", Name: "read_file", Arguments: "{}"}
	a := model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText(strings.Repeat("a", 19800))}
	b := model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("b", 19800))}
	large := model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputParts(model.InputText{Text: strings.Repeat("a", 40000)}, model.InputImage{ImageURL: "image"})}
	pair := []model.InputItem{first, second, a, b}
	opts := CompactionOptions{ContextWindow: 16384, ReserveOutputTokens: 2048}
	for name, items := range map[string][]model.InputItem{
		"native":                  {model.ProviderContext{Protocol: "native", ItemCount: 2, Payload: json.RawMessage("{}")}, first, second, a, b},
		"single multimodal":       {first, large},
		"oversized second result": {first, second, b, large},
		"interleaved":             {first, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("new instruction")}, second, a, b},
		"duplicate":               {first, first, a, a},
		"missing":                 {first, second, b},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := summarizeBatches(t.Context(), model.ModelRequest{}, items, opts, nil, func(context.Context, model.ModelRequest) (string, error) {
				t.Fatal("sent an unsafe or oversized batch")
				return "", nil
			})
			if err == nil {
				t.Fatal("accepted indivisible exchange")
			}
		})
	}
	// The same parallel batch fits with a larger window. Preserve its
	// original ordering and avoid paying for more than one summary.
	opts.ContextWindow = 32768
	calls := 0
	_, err := summarizeBatches(t.Context(), model.ModelRequest{}, pair, opts, nil, func(_ context.Context, req model.ModelRequest) (string, error) {
		calls++
		if len(req.Input.Items) != len(pair)+1 || string(mustMarshal(t, req.Input.Items[:len(pair)])) != string(mustMarshal(t, pair)) {
			t.Fatal("changed an intact batch")
		}
		return "ok", nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
