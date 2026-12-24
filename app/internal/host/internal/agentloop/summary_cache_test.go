package agentloop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/adapters/model"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestSummaryCachePreservesPrefixWithoutToolAuthority(t *testing.T) {
	input := backgroundHistory()
	req := model.ModelRequest{Model: "test", Instructions: "stable", Input: input, Tools: []model.ResponseTool{model.FunctionTool{Name: "lookup"}}, PromptCache: &model.PromptCacheHint{Key: "route", ThreadID: "thread", TurnState: "turn", PrefixItems: 2}}
	summary := buildSummaryRequest(req, input.Items[:1], false, 12000, 500, nil)
	if requestFingerprint(summary.Tools) != requestFingerprint(req.Tools) || summary.ToolChoice == nil || summary.ToolChoice.Mode == nil || *summary.ToolChoice.Mode != "none" {
		t.Fatal("summary lost declarations or enabled tool execution")
	}
	hint := summary.PromptCache
	if hint == nil || hint.Key != "route" || hint.ThreadID != "" || hint.TurnState != "" || hint.PrefixItems != 1 {
		t.Fatal("wrong summary cache routing")
	}
	if req.ToolChoice != nil || req.PromptCache.PrefixItems != 2 || summary.Instructions != req.Instructions || requestFingerprint(summary.Input.Items[0]) != requestFingerprint(input.Items[0]) {
		t.Fatal("mutated main request or prefix")
	}
	req.Tools = []model.ResponseTool{model.FunctionTool{Name: "huge", Description: strings.Repeat("x", 100000)}}
	_, err := summarizeBatches(t.Context(), req, input.Items, false, CompactionOptions{ContextWindow: 16000, ReserveOutputTokens: 1000}, nil, func(_ context.Context, r model.ModelRequest) (string, error) {
		if modelruntime.EstimateInputTokens(r) > summaryInputLimit(16000, 1000) || r.ToolChoice != nil || len(r.Tools) != 0 {
			t.Fatal("unbounded summary metadata")
		}
		return "ok", nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
func TestSummaryRejectsToolOutputEvenWithText(t *testing.T) {
	a, err := NewWithOptions(backgroundRequester(func(context.Context, model.ModelRequest) (*model.ModelResponse, error) {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Content: []model.OutputContentPart{model.OutputText{Text: "ambiguous"}}}, model.OutputFunctionCall{Name: "read", CallID: "a", Arguments: "{}"}}}, nil
	}), streamRegistry(t), AgentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.sendSummaryRequest(t.Context(), State{}, model.ModelRequest{Input: backgroundHistory()}); err == nil {
		t.Fatal("accepted a tool invocation as a summary")
	}
}

func TestManualSummaryOnlyReusesVerifiedRequest(t *testing.T) {
	requester := &scriptedRequester{responses: []*model.ModelResponse{subagentTextResponse("answer")}}
	a, err := NewWithOptions(requester, streamRegistry(t), AgentOptions{ID: "lead", Profile: "demo", Provider: "vendor", Protocol: "responses", Model: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	opts := TaskOptions{ModelContextKey: "bound", ExecutionID: "work"}
	result, err := a.StartWithTranscript(ctx, "run", nil, nil, model.NewResponseInputText("question"), opts, newTestStore(), Options{})
	if err != nil || result.Final == nil {
		t.Fatal(err)
	}
	final, err := cloneJSON(*result.Final)
	if err != nil {
		t.Fatal(err)
	}
	opts.Conversation = final.ConversationState()
	base := model.ModelRequest{Model: "demo", Input: &final.History}
	got := a.ManualCompactionRequest(ctx, "run", opts, base)
	if len(got.Tools) == 0 || requestFingerprint(got.Tools) != requestFingerprint(requester.requests[0].Tools) {
		t.Fatal("failed to reuse matching declarations")
	}
	for _, change := range []string{"binding", "history", "tools", "instructions", "mode", "reasoning"} {
		changed := opts
		switch change {
		case "binding":
			changed.ModelContextKey = "other"
		case "history":
			changed.Conversation.LastRequest.History = "other"
		case "tools":
			changed.Conversation.LastRequest.Tools = "other"
		case "instructions":
			changed.Conversation.LastRequest.Instructions = "other"
		case "mode":
			changed.Conversation.LastRequest.Mode = "other"
		case "reasoning":
			changed.ReasoningEffort = "high"
		}
		if other := a.ManualCompactionRequest(ctx, "run", changed, base); len(other.Tools) != 0 || other.PromptCache != nil {
			t.Errorf("reused mismatched %s", change)
		}
	}
}

func TestSummaryWireDeclarationsAndChoice(t *testing.T) {
	for _, adapter := range modeladapters.Adapters() {
		t.Run(adapter.Protocol, func(t *testing.T) {
			var response string
			key, choice := "tool_choice", `"none"`
			switch adapter.Protocol {
			case "chat-completions":
				response = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
			case "anthropic-messages":
				response = `{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`
				choice = `{"type":"none"}`
			case "gemini-native":
				response = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				key, choice = "toolConfig", `{"functionCallingConfig":{"mode":"NONE"}}`
			case "responses":
				response = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
			default:
				t.Fatal(adapter.Protocol)
			}
			received := make(chan map[string]json.RawMessage, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				received <- body
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, response)
			}))
			defer srv.Close()
			provider, err := adapter.NewProvider("test", model.ProviderConfig{BaseURL: srv.URL, APIKey: rand.Text()})
			if err != nil {
				t.Fatal(err)
			}
			req := model.ModelRequest{Model: "demo", Instructions: "unchanged", Input: backgroundHistory(), Tools: []model.ResponseTool{model.FunctionTool{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}}
			for _, r := range []model.ModelRequest{req, buildSummaryRequest(req, req.Input.Items, false, 12000, 500, nil)} {
				if _, err := provider.CreateResponse(t.Context(), r, model.ModelProfile{Model: "demo", MaxOutputTokens: 128}); err != nil {
					t.Fatal(err)
				}
			}
			first, summary := <-received, <-received
			for _, field := range []string{"tools", "instructions", "system", "systemInstruction"} {
				if !bytes.Equal(first[field], summary[field]) {
					t.Errorf("changed %s", field)
				}
			}
			if len(summary["tools"]) == 0 || string(summary[key]) != choice {
				t.Fatalf("tool choice = %s", summary[key])
			}
		})
	}
}

func TestCustomSummaryCannotBypassBudgetOrAcquireRouting(t *testing.T) {
	mode := "required"
	request := model.ModelRequest{Input: backgroundHistory(), Tools: []model.ResponseTool{model.FunctionTool{Name: "tool"}}, ToolChoice: &model.ToolChoice{Mode: &mode}, PromptCache: &model.PromptCacheHint{Key: "shared", ThreadID: "main", TurnState: "private"}}
	if err := PrepareSummary(&request, 32000, 1024); err != nil {
		t.Fatal(err)
	}
	if request.ToolChoice == nil || *request.ToolChoice.Mode != "none" || request.PromptCache.ThreadID != "" || request.PromptCache.TurnState != "" || request.MaxOutputTokens == nil {
		t.Fatal("invalid custom compaction request")
	}
	if err := PrepareSummary(&request, 200, 100); err == nil {
		t.Fatal("accepted oversized request")
	}
}
