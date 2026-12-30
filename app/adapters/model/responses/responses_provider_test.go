package responses

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/afterlune/lune/app/internal/host/model"
)

func TestWireRequestUsesFastOnlyForSupportedOpenAIModels(t *testing.T) {
	for _, test := range []struct {
		name    string
		url     string
		modelID string
		enabled bool
		want    string
	}{
		{"enabled", "https://api.openai.com/v1/responses", "gpt-6.2-sol", true, "fast"},
		{"disabled", "https://api.openai.com/v1/responses", "gpt-6.2-sol", false, ""},
		{"unsupported model", "https://api.openai.com/v1/responses", "gpt-6.2-unknown", true, ""},
		{"compatible endpoint", "https://api.deepseek.com/responses", "gpt-6.2-sol", true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := New("configured-name", "", test.url, nil)
			request := model.ModelRequest{Model: test.modelID, FastMode: test.enabled}
			if got := provider.wireRequest(request).ServiceTier; got != test.want {
				t.Fatalf("service tier = %q, want %q", got, test.want)
			}
		})
	}
}

func TestWireRequestAddsEmptyOutputTextAnnotationsToAssistantHistory(t *testing.T) {
	request := model.ModelRequest{Input: model.NewResponseInputItems(
		model.UnknownInputItem{Raw: json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"look this dir"}]}`)},
		model.UnknownInputItem{Raw: json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"I will inspect it."}]}`)},
	)}

	wire := New("openai", "", "", nil).wireRequest(request)
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, exists := decoded.Input[0]["content"].([]any)[0].(map[string]any)["annotations"]; exists {
		t.Fatal("user input received output annotations")
	}
	annotations := decoded.Input[1]["content"].([]any)[0].(map[string]any)["annotations"]
	if got, ok := annotations.([]any); !ok || len(got) != 0 {
		t.Fatalf("assistant annotations = %#v, want empty array", annotations)
	}
	if strings.Contains(string(request.Input.Items[1].(model.UnknownInputItem).Raw), "annotations") {
		t.Fatal("wire normalization mutated the stored history item")
	}
}

func TestWireRequestPreservesExistingOutputTextAnnotations(t *testing.T) {
	request := model.ModelRequest{Input: model.NewResponseInputItems(model.UnknownInputItem{
		Raw: json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"linked","annotations":[{"type":"url_citation","url":"https://example.com"}]}]}`),
	})}
	wire := New("openai", "", "", nil).wireRequest(request)
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Input []struct {
			Content []struct {
				Annotations []json.RawMessage `json:"annotations"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Input) != 1 || len(decoded.Input[0].Content) != 1 || len(decoded.Input[0].Content[0].Annotations) != 1 {
		t.Fatalf("annotations were not preserved: %s", raw)
	}
}

func TestResponsesProviderContinuesHistoryWithRequiredArrays(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var request struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request %d: %v", calls, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if calls == 1 {
			if string(request.Input) != `"look this dir"` {
				t.Errorf("first request input = %s", request.Input)
			}
			_, _ = io.WriteString(w, `{"id":"resp_1","status":"completed","output":[{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"},{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"I will inspect the directory."}]}]}`)
			return
		}
		var items []struct {
			Type             string          `json:"type"`
			ID               string          `json:"id"`
			Role             string          `json:"role"`
			Content          json.RawMessage `json:"content"`
			Summary          json.RawMessage `json:"summary"`
			EncryptedContent string          `json:"encrypted_content"`
		}
		if err := json.Unmarshal(request.Input, &items); err != nil {
			t.Errorf("decode follow-up history: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		foundAssistantOutput := false
		foundReasoning := false
		for _, item := range items {
			if item.Type == "reasoning" {
				foundReasoning = true
				if item.ID != "rs_1" || string(item.Summary) != "[]" || item.EncryptedContent != "opaque" {
					t.Errorf("replayed reasoning item = %+v", item)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			if item.Role != "assistant" {
				continue
			}
			var parts []struct {
				Type        string          `json:"type"`
				Annotations json.RawMessage `json:"annotations"`
			}
			if err := json.Unmarshal(item.Content, &parts); err != nil {
				t.Errorf("decode assistant content: %v", err)
				continue
			}
			for _, part := range parts {
				if part.Type == "output_text" {
					foundAssistantOutput = true
					if string(part.Annotations) != "[]" {
						t.Errorf("assistant annotations = %s, want []", part.Annotations)
					}
				}
			}
		}
		if !foundAssistantOutput {
			t.Errorf("follow-up request did not include assistant output: %s", request.Input)
		}
		if !foundReasoning {
			t.Error("follow-up request did not include reasoning")
		}
		_, _ = io.WriteString(w, `{"id":"resp_2","status":"completed","output":[]}`)
	}))
	defer server.Close()

	provider := New("openai", "", server.URL, server.Client())
	first, err := provider.CreateResponse(context.Background(), model.ModelRequest{
		Model: "test-model", Input: model.NewResponseInputText("look this dir"),
	}, model.ModelProfile{})
	if err != nil {
		t.Fatalf("first response: %v", err)
	}
	history := []model.InputItem{
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("look this dir")},
	}
	for _, item := range first.Output {
		if reasoning, ok := item.(model.OutputReasoning); ok {
			history = append(history, model.InputReasoning{ID: reasoning.ID, Summary: reasoning.Summary, Content: reasoning.Content, EncryptedContent: reasoning.EncryptedContent, Status: reasoning.Status})
		} else if msg, ok := item.(model.OutputMessage); ok {
			parts := make([]model.ContentPart, 0, len(msg.Content))
			for _, part := range msg.Content {
				if text, ok := part.(model.OutputText); ok {
					parts = append(parts, text)
				}
			}
			history = append(history, model.InputMessage{Role: msg.Role, Content: model.NewMessageContentParts(parts...)})
		}
	}
	history = append(history, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("continue")})
	second, err := provider.CreateResponse(context.Background(), model.ModelRequest{
		Model: "test-model", Input: model.NewResponseInputItems(history...),
	}, model.ModelProfile{})
	if err != nil {
		t.Fatalf("follow-up response: %v", err)
	}
	if second.Status != "completed" || calls != 2 {
		t.Fatalf("follow-up status = %q after %d requests", second.Status, calls)
	}
}

func TestWireRequestPreservesReasoningSummariesAfterReload(t *testing.T) {
	var reloaded model.ResponseInput
	if err := json.Unmarshal([]byte(`[{"type":"reasoning","id":"rs_saved","summary":[{"type":"summary_text","text":"Existing summary"}],"encrypted_content":"opaque"},{"type":"reasoning","id":"rs_legacy","summary":null,"encrypted_content":"legacy"}]`), &reloaded); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(normalizeHistoryInput(&reloaded, true))
	if err != nil {
		t.Fatal(err)
	}
	var items []struct {
		Summary json.RawMessage `json:"summary"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || !strings.Contains(string(items[0].Summary), "Existing summary") || string(items[1].Summary) != "[]" {
		t.Fatalf("unexpected reloaded reasoning items: %s", raw)
	}
}

func TestChatGPTResponsesCacheAffinityAndTurnState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		var cacheKey string
		if err := json.Unmarshal(body["prompt_cache_key"], &cacheKey); err != nil || cacheKey != "session-id" {
			t.Fatalf("prompt_cache_key = %q, error=%v", cacheKey, err)
		}
		if got := r.Header.Get("session-id"); got != "session-id" {
			t.Fatalf("session-id = %q", got)
		}
		if got := r.Header.Get("thread-id"); got != "thread-id" {
			t.Fatalf("thread-id = %q", got)
		}
		if got := r.Header.Get("x-client-request-id"); got != "thread-id" {
			t.Fatalf("x-client-request-id = %q", got)
		}
		w.Header().Set("x-codex-turn-state", "turn-state-2")
		_, _ = io.WriteString(w, `{"id":"resp-cache","object":"response","status":"completed","model":"gpt-test","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`)
	}))
	defer server.Close()

	provider := NewChatGPT("chatgpt:account", "token", server.URL, server.Client())
	capabilities := provider.PromptCacheCapabilities(model.ModelProfile{Model: "gpt-6-luna"})
	if !capabilities.Key || !capabilities.SessionAffinity || !capabilities.AppendOnlyTools {
		t.Fatalf("capabilities = %#v", capabilities)
	}
	response, err := provider.CreateResponse(context.Background(), model.ModelRequest{
		Model: "gpt-test", Input: model.NewResponseInputText("cached prefix"),
		PromptCache: &model.PromptCacheHint{
			Key: "session-id", ThreadID: "thread-id", TurnState: "turn-state-1",
		},
	}, model.ModelProfile{Model: "gpt-6-luna"})
	if err != nil {
		t.Fatal(err)
	}
	if response.PromptCacheTurnState != "turn-state-2" {
		t.Fatalf("turn state = %q", response.PromptCacheTurnState)
	}
}

func TestOfficialOpenAICacheUsesEndpointAndActualModel(t *testing.T) {
	request := model.ModelRequest{
		Model: "gpt-6.2-sol", Instructions: "fixed instructions",
		Input:       model.NewResponseInputText("user input"),
		PromptCache: &model.PromptCacheHint{Key: "stable"},
	}
	for _, test := range []struct {
		name, endpoint string
		official       bool
	}{
		{"openai-responses", "https://api.openai.com/v1/responses", true},
		{"profile-alias", "https://API.OPENAI.COM:443/v1/responses", true},
		{"openai", "https://api.openai.com.example.test/v1/responses", false},
		{"openai", "http://api.openai.com/v1/responses", false},
		{"openai", "https://api.openai.com:8443/v1/responses", false},
		{"openai", "https://user@api.openai.com/v1/responses", false},
		{"chatgpt:looks-native", "https://example.test/responses", false},
	} {
		provider := New(test.name, "", test.endpoint, nil)
		capabilities := provider.PromptCacheCapabilities(model.ModelProfile{Model: request.Model})
		if capabilities.SessionAffinity || capabilities.Key != test.official || capabilities.AppendOnlyTools != test.official {
			t.Fatalf("%s: unexpected capabilities: %+v", test.endpoint, capabilities)
		}
		wire := provider.wireRequest(request)
		if !test.official {
			if wire.PromptCacheKey != "" || wire.Instructions != request.Instructions || wire.Input != request.Input {
				t.Fatalf("%s: changed a third-party request: %+v", test.endpoint, wire)
			}
			continue
		}
		prefix, err := json.Marshal(wire.Input.Items[0])
		if err != nil || wire.Instructions != "" || wire.PromptCacheKey != "stable" ||
			!strings.Contains(string(prefix), `"role":"developer"`) ||
			!strings.Contains(string(prefix), `"type":"input_text"`) || len(wire.Input.Items) != 2 || *request.Input.Text != "user input" {
			t.Fatalf("%s: unexpected wire prefix %s: %+v, %v", test.endpoint, prefix, wire, err)
		}
		older := request
		older.Model = "gpt-5.5"
		if wire := provider.wireRequest(older); wire.Instructions != older.Instructions || wire.PromptCacheKey != "stable" {
			t.Fatalf("%s: unexpected older model request: %+v", test.endpoint, wire)
		}
	}
}

func TestResponsesCompatibleProviderKeepsDeepSeekWireShape(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("session-id") != "" || r.Header.Get("thread-id") != "" || r.Header.Get("x-codex-turn-state") != "" {
			t.Fatalf("unexpected affinity headers: %#v", r.Header)
		}
		var body struct {
			PromptCacheKey json.RawMessage `json:"prompt_cache_key"`
			Input          json.RawMessage `json:"input"`
			Instructions   string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.PromptCacheKey) != 0 {
			t.Fatalf("DeepSeek received prompt_cache_key: %s", body.PromptCacheKey)
		}
		if body.Instructions != "fixed instructions" {
			t.Fatalf("DeepSeek instructions = %q", body.Instructions)
		}
		if strings.Contains(string(body.Input), `"additional_tools"`) || strings.Contains(string(body.Input), `"read_file"`) {
			t.Fatalf("DeepSeek received OpenAI-only tool additions: %s", body.Input)
		}
		w.Header().Set("x-codex-turn-state", "unsolicited")
		_, _ = io.WriteString(w, `{"id":"resp-deepseek","object":"response","status":"completed","model":"deepseek-flash","output":[],"usage":{"input_tokens":256,"input_tokens_details":{"cached_tokens":192},"output_tokens":1,"total_tokens":257}}`)
	}))
	defer server.Close()

	provider := New("deepseek", "token", server.URL, server.Client())
	capabilities := provider.PromptCacheCapabilities(model.ModelProfile{})
	if capabilities != (model.PromptCacheCapabilities{}) {
		t.Fatalf("DeepSeek capabilities = %#v", capabilities)
	}
	response, err := provider.CreateResponse(context.Background(), model.ModelRequest{
		Model: "deepseek-flash", Instructions: "fixed instructions",
		Input: model.NewResponseInputItems(
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("hello")},
			model.InputAdditionalTools{Role: model.RoleDeveloper, Tools: []model.ResponseTool{
				model.FunctionTool{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)},
			}},
			&model.UnknownInputItem{Raw: json.RawMessage(`{"type":"additional_tools","tools":[]}`)},
		),
		PromptCache: &model.PromptCacheHint{Key: "must-not-leak", ThreadID: "must-not-leak"},
	}, model.ModelProfile{})
	if err != nil {
		t.Fatal(err)
	}
	if response.PromptCacheTurnState != "" {
		t.Fatal("accepted routing state from a compatible endpoint")
	}
	if response.Usage.InputTokensDetails.CachedTokens != 192 {
		t.Fatalf("DeepSeek usage = %+v", response.Usage)
	}
}

func TestCompactEndpointDistinguishesUnsupportedFromGatewayFailure(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented, 550, http.StatusBadGateway} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var request responsesCompactWireRequest
				if json.NewDecoder(r.Body).Decode(&request) != nil || !strings.Contains(request.Instructions, "context checkpoint") || !strings.HasSuffix(request.Instructions, model.HandoffRules) {
					t.Error("missing standalone handoff contract")
				}
				http.Error(w, "no compact route", status)
			}))
			defer server.Close()
			provider := New("vendor", "key", server.URL, server.Client())
			provider.official = true
			for range 2 {
				_, err := provider.CompactResponse(context.Background(), model.ModelRequest{Model: "m", Instructions: "compact"}, model.ModelProfile{Model: "m"})
				unsupported := status == 404 || status == 405 || status == 501
				if err == nil || errors.Is(err, model.ErrCompactionUnsupported) != unsupported {
					t.Fatalf("status %d error = %v, unsupported=%v", status, err, unsupported)
				}
			}
			want := int32(2)
			if status == 404 || status == 405 || status == 501 {
				want = 1
			}
			if calls.Load() != want {
				t.Fatalf("requests=%d want %d", calls.Load(), want)
			}
		})
	}
}

func TestGenerationStartFromReasoningItem(t *testing.T) {
	raw := `{"type":"response.output_item.added","item":{"type":"reasoning","id":"r","summary":[]}}`
	var event model.ResponseStreamEvent
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		t.Fatal(err)
	}
	got := normalizeResponsesStreamEvent(event, raw)
	if got.Type != model.ModelStreamGenerationStarted || got.Delta != "" || string(got.Raw) != raw {
		t.Fatal(got)
	}
}

func TestFunctionCompletionRequiresOutputItemDone(t *testing.T) {
	raw := `{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc1","call_id":"c1","name":"read_file","arguments":"{}","status":"completed"}}`
	var e model.ResponseStreamEvent
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	got := normalizeResponsesStreamEvent(e, raw)
	if got.Type != model.ModelStreamToolCompleted || got.ToolCall == nil || got.ToolCall.CallID != "c1" || got.OutputIndex == nil || *got.OutputIndex != 2 {
		t.Fatalf("%+v", got)
	}
	e.Type = model.EventFunctionCallArgumentsDone
	if normalizeResponsesStreamEvent(e, "").Type == model.ModelStreamToolCompleted {
		t.Fatal("arguments alone cannot dispatch a call")
	}
}

func TestAudioReplayPreservesToolOrderAndHistory(t *testing.T) {
	input := model.NewResponseInputItems(
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputParts(model.InputText{Text: "first"}, model.InputAudio{Format: "mp3", Data: "YQ=="})},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputParts(model.InputAudio{Format: "wav", Data: "Yg=="})},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("next")})
	before, _ := json.Marshal(input)
	items := normalizeHistoryInput(input, false).Items
	if len(items) != 4 || items[0].(model.InputFunctionCallOutput).CallID != "a" || items[1].(model.InputFunctionCallOutput).CallID != "b" || items[2].(model.InputMessage).Role != model.RoleUser {
		t.Fatalf("order: %#v", items)
	}
	raw, err := json.Marshal(items[2])
	if err != nil || !strings.Contains(string(raw), `"audio_url":"data:audio/mpeg;base64,YQ=="`) || !strings.Contains(string(raw), `"audio_url":"data:audio/wav;base64,Yg=="`) {
		t.Fatalf("wire %s: %v", raw, err)
	}
	after, _ := json.Marshal(input)
	if string(before) != string(after) {
		t.Fatal("history changed")
	}
}

func TestResponsesReplayScopesReusedIDsToCompletedPairs(t *testing.T) {
	call := model.InputFunctionCall{CallID: "read", Name: "read_file", Arguments: "{}"}
	out := model.InputFunctionCallOutput{CallID: "read", Output: model.NewToolOutputText("old")}
	input := model.NewResponseInputItems(call, out,
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("new turn")},
		model.UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","name":"read_file","call_id":"read","arguments":"{}","extra":"keep"}`)},
		model.InputFunctionCallOutput{CallID: "read", Output: model.NewToolOutputText("new")})
	wire := func() []json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(normalizeHistoryInput(input, false))
		if err != nil {
			t.Fatal(err)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatal(err)
		}
		return items
	}
	id := func(raw json.RawMessage) string {
		t.Helper()
		var v struct {
			ID string `json:"call_id"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	original, _ := json.Marshal(input)
	first := wire()
	if len(first) != 5 || id(first[0]) != "read" || id(first[1]) != "read" || id(first[3]) == "read" || id(first[3]) == "" || id(first[3]) != id(first[4]) || !strings.Contains(string(first[3]), "keep") || !strings.Contains(string(first[4]), "new") {
		t.Fatalf("wrong replay: %s", first)
	}
	after, _ := json.Marshal(input)
	if string(original) != string(after) {
		t.Fatal("mutated stored calls")
	}
	// A future pair may use an ID that we already reserved on the wire.
	call.CallID = id(first[3])
	out.CallID = call.CallID
	input.Items = append(input.Items, call, out)
	second := wire()
	for i := range first {
		if string(first[i]) != string(second[i]) {
			t.Fatal("changed cached item", i)
		}
	}
	if id(second[5]) == call.CallID || id(second[5]) != id(second[6]) {
		t.Fatal("generated collision")
	}
}

func TestResponsesDoesNotRepairOverlappingCalls(t *testing.T) {
	input := model.NewResponseInputItems(model.InputFunctionCall{CallID: "x"}, model.InputFunctionCall{CallID: "x"}, model.InputFunctionCallOutput{CallID: "x"})
	if normalizeHistoryInput(input, false) != input {
		t.Fatal("ambiguous provider calls were silently rewritten")
	}
}

func TestCompactionFallbackRequiresRejectedOption(t *testing.T) {
	wire := responsesWireRequest{ResponsesRequest: ResponsesRequest{ContextManagement: model.ServerCompaction(1000)}}
	for _, failure := range []*model.RequestError{
		{StatusCode: 401, Category: model.ErrorAuthentication},
		{StatusCode: 429, Category: model.ErrorRateLimit},
		{StatusCode: 400, Category: model.ErrorQuota},
		{StatusCode: 503, Category: model.ErrorUnavailable},
	} {
		failure.Parameter = "context_management"
		if errors.Is(inlineError(wire, failure), model.ErrCompactionUnsupported) {
			t.Fatalf("unexpected fallback for %v", failure)
		}
	}
	if !errors.Is(inlineError(wire, &model.RequestError{StatusCode: 400, Category: model.ErrorInvalidRequest, Parameter: "context_management"}), model.ErrCompactionUnsupported) {
		t.Fatal("missing unsupported option fallback")
	}
}
