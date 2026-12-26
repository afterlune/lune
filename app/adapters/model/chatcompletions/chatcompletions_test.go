package chatcompletions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestChatCompletionsAdapterAllowsUnauthenticatedLocalEndpoint(t *testing.T) {
	var authHeader string
	var requestPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		requestPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-1",
			"model": "qwen2.5-coder:32b",
			"choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": "ok"}}],
			"usage": {"prompt_tokens": 12, "completion_tokens": 4, "total_tokens": 16}
		}`))
	}))
	defer server.Close()

	adapter := Adapter(server.Client())
	provider, err := adapter.NewProvider("ollama", model.ProviderConfig{
		Protocol: Protocol,
		BaseURL:  server.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("NewProvider without APIKey: %v", err)
	}
	resp, err := provider.CreateResponse(context.Background(), model.ModelRequest{
		Input: model.NewResponseInputText("hi"),
	}, model.ModelProfile{Provider: "ollama", Model: "qwen2.5-coder:32b"})
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	if requestPath != "/v1/chat/completions" {
		t.Fatalf("request path = %q, want /v1/chat/completions", requestPath)
	}
	if authHeader != "" {
		t.Fatalf("sent Authorization header without API key: %q", authHeader)
	}
	if resp.Status != "completed" || resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 4 || resp.Usage.TotalTokens != 16 {
		t.Fatalf("unexpected response: %#v", resp)
	}
}

func TestChatCompletionsRequestEncodingToolsImagesAndStructuredOutput(t *testing.T) {
	strict := true
	req := model.ModelRequest{
		Instructions: "Be concise.",
		Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleDeveloper, Content: model.NewMessageText("[Runtime context]\nPlan mode")},
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect workspace")},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("Running tools")},
			model.InputFunctionCall{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.txt"}`},
			model.InputFunctionCall{CallID: "call-2", Name: "read_file", Arguments: `{"path":"b.png"}`},
			model.InputFunctionCallOutput{CallID: "call-1", Output: model.NewToolOutputParts(model.InputText{Text: "alpha"}, model.InputAudio{Format: "wav", Data: "YQ=="})},
			model.InputFunctionCallOutput{CallID: "call-2", Output: model.NewToolOutputParts(
				model.InputText{Text: "Loaded png"},
				model.InputImage{ImageURL: "data:image/png;base64,AAAA", Detail: "low"},
			)},
		),
		Tools: []model.ResponseTool{
			model.FunctionTool{
				Name:        "read_file",
				Description: "Read file",
				Parameters:  json.RawMessage(`{"type":"object"}`),
				Strict:      &strict,
			},
		},
		ToolChoice: &model.ToolChoice{Named: &model.NamedToolChoice{Name: "read_file"}},
		Text: &model.ResponseText{Format: model.ResponseTextFormat{
			Type:   model.TextFormatJSONSchema,
			Name:   "audit",
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`),
			Strict: &strict,
		}},
	}
	wireReq, err := toChatRequest(req, model.ModelProfile{Model: "gpt-test", MaxOutputTokens: 2048}, true)
	if err != nil {
		t.Fatalf("toChatRequest: %v", err)
	}
	// Expected message sequence:
	// 0: system (Instructions)
	// 1: user ([Runtime context] mapped via InlineRole)
	// 2: user (Inspect workspace)
	// 3: assistant ("Running tools" + merged 2 tool_calls)
	// 4: tool (call-1)
	// 5: tool (call-2)
	// 6: user (audio and image, flushed after all consecutive tool messages)
	if len(wireReq.Messages) != 7 {
		t.Fatalf("messages count = %d, want 7: %#v", len(wireReq.Messages), wireReq.Messages)
	}
	if wireReq.Messages[0].Role != "system" || wireReq.Messages[1].Role != "user" {
		t.Fatalf("unexpected leading roles: %#v", wireReq.Messages[:2])
	}
	if wireReq.Messages[3].Role != "assistant" || len(wireReq.Messages[3].ToolCalls) != 2 {
		t.Fatalf("assistant tool calls were not merged cleanly: %#v", wireReq.Messages[3])
	}
	if wireReq.Messages[4].Role != "tool" || wireReq.Messages[5].Role != "tool" || wireReq.Messages[6].Role != "user" {
		t.Fatalf("tool/image ordering wrong: %#v", wireReq.Messages[4:])
	}
	media := wireReq.Messages[6].Content.([]map[string]any)
	if len(media) != 3 || !strings.Contains(media[0]["text"].(string), "call-1") || media[1]["type"] != "input_audio" || media[2]["type"] != "image_url" {
		t.Fatalf("tool media: %#v", media)
	}
	if wireReq.ResponseFormat["type"] != "json_schema" || !wireReq.Stream || wireReq.StreamOptions["include_usage"] != true {
		t.Fatalf("response_format/stream invalid: %#v", wireReq)
	}
}

func TestChatCompletionsStreamAccumulatesReasoningTextToolCallsAndUsage(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Think "}}]}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"reasoning_content":"step."}}]}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"content":"Done "}}]}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"content":"now."}}]}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}}]}}],"finish_reason":"tool_calls"}`,
		"",
		`data: {"id":"cmpl-1","model":"deepseek-r1","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":20,"total_tokens":70,"prompt_tokens_details":{"cached_tokens":16},"completion_tokens_details":{"reasoning_tokens":8}}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")

	var events []model.ModelStreamEvent
	resp, err := readChatStream(context.Background(), strings.NewReader(sse), func(ev model.ModelStreamEvent) error {
		events = append(events, ev)
		return nil
	}, "fallback")
	if err != nil {
		t.Fatalf("readChatStream: %v", err)
	}
	if resp.Status != "completed" || len(resp.Output) != 3 {
		t.Fatalf("response = %#v", resp)
	}
	if reasoning, ok := resp.Output[0].(model.OutputReasoning); !ok || reasoning.Content[0].Text != "Think step." {
		t.Fatalf("reasoning output = %#v", resp.Output[0])
	}
	if msg, ok := resp.Output[1].(model.OutputMessage); !ok || msg.Content[0].(model.OutputText).Text != "Done now." {
		t.Fatalf("message output = %#v", resp.Output[1])
	}
	if tc, ok := resp.Output[2].(model.OutputFunctionCall); !ok || tc.CallID != "call_a" || tc.Name != "read_file" || tc.Arguments != `{"path":"x"}` {
		t.Fatalf("tool call output = %#v", resp.Output[2])
	}
	if resp.Usage.InputTokens != 50 || resp.Usage.OutputTokens != 20 || resp.Usage.InputTokensDetails.CachedTokens != 16 || resp.Usage.OutputTokensDetails.ReasoningTokens != 8 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	if events[len(events)-1].Type != model.ModelStreamCompleted {
		t.Fatalf("last event = %#v, want completed", events[len(events)-1])
	}
}

func TestChatCompletionsStreamDetectsPrematureEOFAndErrors(t *testing.T) {
	truncated := "data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n"
	if _, err := readChatStream(context.Background(), strings.NewReader(truncated), nil, "m"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestChatCompletionsStreamClassifiesMalformedDataAsProtocol(t *testing.T) {
	valid := `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"first"}}]}` + "\n\n"
	for name, stream := range map[string]string{
		"first event": "data: {broken\n\n",
		"later event": valid + "data: {broken\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readChatStream(context.Background(), strings.NewReader(stream), nil, "m")
			var requestErr *model.RequestError
			if !errors.As(err, &requestErr) || requestErr.Category != model.ErrorProtocol || requestErr.Code != "invalid_json" || requestErr.Retryable() {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestMissingCallIDsAreFreshAcrossResponses(t *testing.T) {
	const calls = `[{"index":0,"type":"function","function":{"name":"read_file","arguments":"{}"}}]`
	seen := map[string]bool{}
	for range 2 {
		plain, err := decodeChatResponse([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":`+calls+`},"finish_reason":"tool_calls"}]}`), "m")
		if err != nil {
			t.Fatal(err)
		}
		sse := "data: " + `{"choices":[{"delta":{"tool_calls":` + calls + `},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
		streamed, err := readChatStream(t.Context(), strings.NewReader(sse), nil, "m")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []*model.ModelResponse{plain, streamed} {
			id := r.Output[0].(model.OutputFunctionCall).CallID
			if id == "" || seen[id] {
				t.Fatalf("invalid generated ID %q", id)
			}
			seen[id] = true
		}
	}
}

func TestChatCacheUsageFields(t *testing.T) {
	for _, tc := range []struct {
		fields string
		want   int64
	}{
		{`"prompt_cache_hit_tokens":12`, 12},
		{`"prompt_cache_hit_tokens":12,"prompt_tokens_details":{}`, 12},
		{`"prompt_cache_hit_tokens":12,"prompt_tokens_details":{"cached_tokens":7}`, 7},
		{`"prompt_cache_hit_tokens":12,"prompt_tokens_details":{"cached_tokens":0}`, 0},
		{`"prompt_cache_hit_tokens":99`, 0},
	} {
		body := `{"choices":[],"usage":{"prompt_tokens":20,` + tc.fields + `}}`
		reply, err := decodeChatResponse([]byte(body), "deepseek-flash")
		if err != nil || reply.Usage.InputTokensDetails.CachedTokens != tc.want {
			t.Fatalf("JSON %s: %+v %v", tc.fields, reply, err)
		}
		stream := "data: " + body + "\n\ndata: [DONE]\n\n"
		reply, err = readChatStream(t.Context(), strings.NewReader(stream), nil, "deepseek-flash")
		if err != nil || reply.Usage.InputTokensDetails.CachedTokens != tc.want {
			t.Fatalf("SSE %s: %+v %v", tc.fields, reply, err)
		}
	}
}

func TestChatCacheCounterPresence(t *testing.T) {
	for _, raw := range []string{`{"usage":{"prompt_tokens":5}}`, `{"usage":{"prompt_tokens":5,"prompt_cache_hit_tokens":0}}`, `{"usage":{"prompt_tokens":5,"prompt_tokens_details":{"cached_tokens":0}}}`} {
		r, err := decodeChatResponse([]byte(raw), "test")
		if err != nil || r.Usage.InputTokensDetails.HasCacheRead() != strings.Contains(raw, "cache") {
			t.Fatal(raw, err)
		}
	}
}
