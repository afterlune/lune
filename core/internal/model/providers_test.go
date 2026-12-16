package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/adapters/responses"
	publicmodel "github.com/afterlune/lune/core/model"
)

type hostProviderProbe struct {
	request  publicmodel.ModelRequest
	response *publicmodel.ModelResponse
}

type capableHostProviderProbe struct{ hostProviderProbe }

func (capableHostProviderProbe) ProtocolCapabilities() publicmodel.ProtocolCapabilities {
	return publicmodel.ProtocolCapabilities{ServerCompaction: true, InputAudio: true}
}

func (capableHostProviderProbe) CompactResponse(context.Context, publicmodel.ModelRequest, publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func (p *hostProviderProbe) Name() string { return "host" }

func (p *hostProviderProbe) CreateResponse(_ context.Context, request publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	p.request = request
	return p.response, nil
}

func (p *hostProviderProbe) StreamResponse(ctx context.Context, request publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, request, profile)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: response}); err != nil {
			return nil, err
		}
	}
	return response, nil
}

func TestHostProviderUsesSharedResponseDTOs(t *testing.T) {
	probe := &hostProviderProbe{response: &publicmodel.ModelResponse{Status: "completed", PromptCacheTurnState: "turn-state"}}
	catalog, err := NewProviderCatalogWithHostProviders(Config{
		Providers: map[string]ProviderConfig{"host": {}},
		Models:    map[string]ModelProfile{"main": {Provider: "host", Model: "host-model"}}, DefaultModel: "main",
	}, map[string]publicmodel.Provider{"host": probe}, nil)
	if err != nil {
		t.Fatalf("create provider catalog: %v", err)
	}
	provider := catalog.providers["host"]
	if _, ok := provider.(hostProvider); !ok {
		t.Fatal("host provider is missing the isolation adapter")
	}
	request := ModelRequest{Input: NewResponseInputItems(
		InputReasoning{EncryptedContent: "opaque-state"},
		InputFunctionCallOutput{CallID: "call-1", TranscriptOnly: []ContentPart{InputText{Text: "host-only"}}},
	), PromptCache: &publicmodel.PromptCacheHint{Key: "host-cache-key", PrefixItems: 1}}
	response, err := provider.CreateResponse(context.Background(), request, ModelProfile{Provider: "host", Model: "host-model"})
	if err != nil {
		t.Fatalf("create response: %v", err)
	}
	if response == probe.response || response.Status != probe.response.Status {
		t.Fatalf("host provider response = %#v, want an isolated copy of %#v", response, probe.response)
	}
	if response.PromptCacheTurnState != "turn-state" {
		t.Fatalf("host response turn state = %q", response.PromptCacheTurnState)
	}
	if probe.request.PromptCache == nil || *probe.request.PromptCache != *request.PromptCache || probe.request.PromptCache == request.PromptCache {
		t.Fatalf("host prompt-cache hint = %#v, want an isolated copy of %#v", probe.request.PromptCache, request.PromptCache)
	}
	reasoning, ok := probe.request.Input.Items[0].(publicmodel.InputReasoning)
	if !ok || reasoning.EncryptedContent != "opaque-state" {
		t.Fatalf("host provider request = %#v, encrypted content was not preserved", probe.request.Input)
	}
	transcriptOnly, ok := probe.request.Input.Items[1].(publicmodel.InputFunctionCallOutput)
	if !ok || len(transcriptOnly.TranscriptOnly) != 0 {
		t.Fatalf("host provider received transcript-only content: %#v", probe.request.Input.Items[1])
	}

	var event ModelStreamEvent
	if _, err := provider.StreamResponse(context.Background(), request, ModelProfile{Provider: "host", Model: "host-model"}, func(got ModelStreamEvent) error {
		event = got
		return nil
	}); err != nil {
		t.Fatalf("stream response: %v", err)
	}
	if event.Type != ModelStreamCompleted || event.Response == nil || event.Response.Status != probe.response.Status {
		t.Fatalf("host stream event = %#v", event)
	}
}

func TestDirectProviderDeclaresItsOwnProtocolCapabilities(t *testing.T) {
	provider := capableHostProviderProbe{}
	_, err := NewProviderCatalogWithHostProviders(Config{
		Providers: map[string]ProviderConfig{"host": {ServerCompaction: true}},
		Models: map[string]ModelProfile{"main": {
			Provider: "host", Model: "host-model", SupportsInputAudio: true,
		}},
		DefaultModel: "main",
	}, map[string]publicmodel.Provider{"host": &provider}, nil)
	if err != nil {
		t.Fatalf("bind direct provider without protocol name: %v", err)
	}
}

func TestResolveModelIDUsesOverrideAndProfileFallback(t *testing.T) {
	profile := ModelProfile{Model: "configured-model"}
	if got := resolveModelID("task-model", profile); got != "task-model" {
		t.Fatalf("override model = %q, want task-model", got)
	}
	if got := resolveModelID("", profile); got != "configured-model" {
		t.Fatalf("fallback model = %q, want configured-model", got)
	}
}

func TestServerCompactionRequiresAdapterCapability(t *testing.T) {
	config := Config{
		Providers: map[string]ProviderConfig{
			"provider": {Protocol: "custom-wire", BaseURL: "https://example.test", APIKey: "key", ServerCompaction: true},
		},
		Models:       map[string]ModelProfile{"main": {Provider: "provider", Model: "custom-model"}},
		DefaultModel: "main",
	}
	adapter := publicmodel.ProtocolAdapter{Protocol: "custom-wire", NewProvider: func(name string, _ publicmodel.ProviderConfig) (publicmodel.Provider, error) {
		return &hostProviderProbe{}, nil
	}}
	if _, err := NewProviderCatalogWithHostProviders(config, nil, []publicmodel.ProtocolAdapter{adapter}); err == nil || !strings.Contains(err.Error(), "does not support server compaction") {
		t.Fatalf("catalog error = %v, want missing server compaction capability", err)
	}
}

func TestAdapterCompactionCapabilityRequiresProviderImplementation(t *testing.T) {
	config := Config{
		Providers:    map[string]ProviderConfig{"host": {Protocol: "custom-wire"}},
		Models:       map[string]ModelProfile{"main": {Provider: "host", Model: "custom-model"}},
		DefaultModel: "main",
	}
	adapter := publicmodel.ProtocolAdapter{
		Protocol: "custom-wire", Capabilities: publicmodel.ProtocolCapabilities{ServerCompaction: true},
		NewProvider: func(string, publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return &hostProviderProbe{}, nil
		},
	}
	if _, err := NewProviderCatalogWithHostProviders(config, nil, []publicmodel.ProtocolAdapter{adapter}); err == nil || !strings.Contains(err.Error(), "does not implement CompactionProvider") {
		t.Fatalf("catalog error = %v, want a compaction implementation error", err)
	}
}

func TestInputAudioCapabilityRequiresAdapterCapability(t *testing.T) {
	config := Config{
		Providers: map[string]ProviderConfig{
			"provider": {Protocol: "custom-wire", BaseURL: "https://example.test", APIKey: "key"},
		},
		Models:       map[string]ModelProfile{"main": {Provider: "provider", Model: "custom-model", SupportsInputAudio: true}},
		DefaultModel: "main",
	}
	adapter := publicmodel.ProtocolAdapter{Protocol: "custom-wire", NewProvider: func(name string, _ publicmodel.ProviderConfig) (publicmodel.Provider, error) {
		return &hostProviderProbe{}, nil
	}}
	if _, err := NewProviderCatalogWithHostProviders(config, nil, []publicmodel.ProtocolAdapter{adapter}); err == nil || !strings.Contains(err.Error(), "supportsInputAudio") {
		t.Fatalf("catalog error = %v, want input audio capability error", err)
	}
}

func TestRequiredOutputLimitComesFromAdapterCapability(t *testing.T) {
	config := Config{
		Providers:    map[string]ProviderConfig{"provider": {Protocol: "custom-wire"}},
		Models:       map[string]ModelProfile{"main": {Provider: "provider", Model: "custom-model"}},
		DefaultModel: "main",
	}
	adapter := publicmodel.ProtocolAdapter{
		Protocol: "custom-wire", Capabilities: publicmodel.ProtocolCapabilities{RequiresMaxOutputTokens: true},
		NewProvider: func(name string, _ publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return &hostProviderProbe{}, nil
		},
	}
	if _, err := NewProviderCatalogWithHostProviders(config, nil, []publicmodel.ProtocolAdapter{adapter}); err == nil || !strings.Contains(err.Error(), "requires maxOutputTokens") {
		t.Fatalf("catalog error = %v, want missing maxOutputTokens", err)
	}
}

func TestDeepSeekProviderCreateResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ds-key" {
			t.Errorf("authorization = %q", got)
		}
		var request struct {
			Model          string `json:"model"`
			Stream         bool   `json:"stream"`
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if request.Model != "deepseek-override" || request.Stream {
			t.Errorf("request model/stream = %q/%v", request.Model, request.Stream)
		}
		if request.PromptCacheKey != "" {
			t.Errorf("unsupported prompt_cache_key leaked into DeepSeek request: %q", request.PromptCacheKey)
		}
		_, _ = fmt.Fprint(w, `{"id":"resp-1","object":"response","status":"completed","model":"deepseek-test","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}`)
	}))
	defer server.Close()
	provider := newResponsesProvider("provider-a", "ds-key", server.URL+"/responses", server.Client())
	profile := ModelProfile{Provider: "provider-a", Model: "deepseek-test"}
	response, err := provider.CreateResponse(context.Background(), ResponseRequest{
		Model: "deepseek-override", Input: NewResponseInputText("hi"),
		PromptCache: &PromptCacheHint{Key: "must-not-be-sent"},
	}, profile)
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	if response.ID != "resp-1" || response.Usage.TotalTokens != 6 {
		t.Fatalf("response = %#v", response)
	}
}

func TestProviderCatalogAllowsUnauthenticatedProviders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("unauthenticated provider sent Authorization %q", got)
		}
		_, _ = fmt.Fprint(w, `{"id":"resp-open","object":"response","status":"completed","model":"local-model","output":[]}`)
	}))
	defer server.Close()
	config := Config{
		Providers:    map[string]ProviderConfig{"local": {Protocol: "responses", BaseURL: server.URL}},
		Models:       map[string]ModelProfile{"main": {Provider: "local", Model: "local-model"}},
		DefaultModel: "main",
	}
	catalog, err := NewProviderCatalog(config)
	if err != nil {
		t.Fatalf("create unauthenticated provider catalog: %v", err)
	}
	provider := catalog.providers["local"]
	if provider == nil {
		t.Fatal("unauthenticated provider was omitted from the catalog")
	}
	if _, err := provider.CreateResponse(context.Background(), ResponseRequest{
		Model: "local-model", Input: NewResponseInputText("hello"),
	}, ModelProfile{Provider: "local", Model: "local-model"}); err != nil {
		t.Fatalf("call unauthenticated provider: %v", err)
	}

}

type fixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f fixtureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenAIResponsesSendsPromptCacheKey(t *testing.T) {
	transport := fixtureRoundTripper(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.Header.Get("session-id") != "" || r.Header.Get("thread-id") != "" {
			t.Error("the official API request carried ChatGPT affinity headers")
		}
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		var key string
		if err := json.Unmarshal(request["prompt_cache_key"], &key); err != nil || key != "lune-cache-key" {
			t.Errorf("prompt_cache_key = %q, error=%v", key, err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"id":"resp-cache","object":"response","status":"completed","model":"gpt-test","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`,
		))}, nil
	})
	provider := newResponsesProvider("openai-responses", "openai-key", "https://api.openai.com/v1", &http.Client{Transport: transport})
	_, err := provider.CreateResponse(context.Background(), ModelRequest{
		Model: "gpt-test", Input: NewResponseInputText("cached prefix"),
		PromptCache: &PromptCacheHint{Key: "lune-cache-key", PrefixItems: 1, ThreadID: "lune-thread"},
	}, ModelProfile{Provider: "provider-b", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
}

func TestResponsesProviderSendsServerCompactionConfiguration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		var management []ContextManagementItem
		if err := json.Unmarshal(request["context_management"], &management); err != nil {
			t.Fatalf("decode context_management: %v", err)
		}
		if len(management) != 1 || management[0] != (ContextManagementItem{Type: "compaction", CompactThreshold: 51200}) {
			t.Fatalf("context management = %#v", management)
		}
		_, _ = fmt.Fprint(w, `{"id":"resp-compact","object":"response","status":"completed","model":"openai-test","output":[{"type":"compaction","id":"cmp_1","encrypted_content":"opaque-state","created_by":"responses.compact"}],"usage":{"input_tokens":50000,"output_tokens":2,"total_tokens":50002}}`)
	}))
	defer server.Close()
	provider := responses.NewChatGPT("openai", "test-key", server.URL, server.Client())
	response, err := provider.CreateResponse(context.Background(), ModelRequest{
		Model: "openai-test", Input: NewResponseInputText("continue"),
		ContextManagement: []ContextManagementItem{{Type: "compaction", CompactThreshold: 51200}},
	}, ModelProfile{Provider: "openai", Model: "openai-test"})
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	if len(response.Output) != 1 {
		t.Fatalf("output = %#v", response.Output)
	}
	compaction, ok := response.Output[0].(OutputCompaction)
	if !ok || compaction.ID != "cmp_1" || compaction.EncryptedContent != "opaque-state" || compaction.CreatedBy != "responses.compact" {
		t.Fatalf("compaction output = %#v", response.Output[0])
	}
}

func TestResponsesProviderCompactResponseUsesStandaloneEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses/compact" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer compact-key" {
			t.Errorf("authorization = %q", got)
		}
		var request struct {
			Model        string          `json:"model"`
			Input        json.RawMessage `json:"input"`
			Instructions string          `json:"instructions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.Model != "gpt-test" || !strings.Contains(string(request.Input), "continue this work") || !strings.Contains(request.Instructions, "context checkpoint") {
			t.Errorf("compact request = %#v", request)
		}
		_, _ = fmt.Fprint(w, `{"id":"compact-response","object":"response.compaction","status":"completed","model":"gpt-test","output":[{"type":"compaction","id":"cmp-1","encrypted_content":"opaque-state","created_by":"responses.compact"}],"usage":{"input_tokens":12000,"output_tokens":30,"total_tokens":12030}}`)
	}))
	defer server.Close()
	provider := responses.NewChatGPT("provider-b", "compact-key", server.URL+"/v1/responses", server.Client())
	response, err := provider.CompactResponse(context.Background(), ModelRequest{
		Input:        NewResponseInputText("continue this work"),
		Instructions: "Create a context checkpoint.",
	}, ModelProfile{Provider: "provider-b", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("CompactResponse: %v", err)
	}
	if response.ID != "compact-response" || len(response.Output) != 1 {
		t.Fatalf("response = %#v", response)
	}
	compaction, ok := response.Output[0].(OutputCompaction)
	if !ok || compaction.EncryptedContent != "opaque-state" {
		t.Fatalf("compaction output = %#v", response.Output[0])
	}
}

func TestResponsesProviderCompactResponseReportsUnsupportedEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected third-party compact request")
		http.NotFound(w, r)
	}))
	defer server.Close()
	provider := newResponsesProvider("provider-b", "compact-key", server.URL+"/responses", server.Client())
	_, err := provider.CompactResponse(context.Background(), ModelRequest{
		Model: "gpt-test", Input: NewResponseInputText("continue this work"),
	}, ModelProfile{Provider: "provider-b", Model: "gpt-test"})
	if !errors.Is(err, ErrCompactionUnsupported) {
		t.Fatalf("CompactResponse error = %v, want ErrCompactionUnsupported", err)
	}
}

func TestDeepSeekProviderStreamsNormalizedEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q", got)
		}
		var request ResponseRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Stream || request.Model != "deepseek-stream-override" {
			t.Errorf("stream request = %#v, error = %v", request, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"delta\":\"hi\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp-stream\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"deepseek-test\",\"output\":[],\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n")
	}))
	defer server.Close()
	provider := newResponsesProvider("provider-a", "ds-key", server.URL, server.Client())
	var events []ModelStreamEvent
	response, err := provider.StreamResponse(context.Background(), ResponseRequest{Model: "deepseek-stream-override", Input: NewResponseInputText("hi")}, ModelProfile{Model: "deepseek-test"}, func(event ModelStreamEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamResponse: %v", err)
	}
	if response.ID != "resp-stream" || len(events) != 2 || events[0].Delta != "hi" || events[0].Type != ModelStreamTextDelta {
		t.Fatalf("response=%#v events=%#v", response, events)
	}
}

func TestAnthropicMessagesMapsToolsImagesUsageAndErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("request path = %q", r.URL.Path)
		}
		if got := r.Header.Get("x-api-key"); got != "anthropic-key" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got != "2023-06-01" {
			t.Errorf("anthropic-version = %q", got)
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if _, leaked := request["context_management"]; leaked {
			t.Errorf("Responses-only context management leaked into Anthropic request: %#v", request["context_management"])
		}
		encoded, _ := json.Marshal(request)
		for _, expected := range []string{`"model":"claude-override"`, `"max_tokens":2048`, `"type":"tool_use"`, `"type":"tool_result"`, `"type":"image"`, `"input_schema"`} {
			if !strings.Contains(string(encoded), expected) {
				t.Errorf("request missing %s: %s", expected, encoded)
			}
		}
		_, _ = fmt.Fprint(w, `{"id":"msg-1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"reading"},{"type":"tool_use","id":"toolu-1","name":"read_file","input":{"path":"a.go"}}],"stop_reason":"tool_use","usage":{"input_tokens":11,"output_tokens":5,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`)
	}))
	defer server.Close()
	provider := newAnthropicMessagesProvider("provider-c", "anthropic-key", server.URL+"/v1/messages", server.Client())
	profile := ModelProfile{Provider: "provider-c", Model: "claude-test", MaxOutputTokens: 2048}
	request := ResponseRequest{
		Model:        "claude-override",
		Instructions: "Inspect safely.",
		Input: NewResponseInputItems(
			InputMessage{Role: RoleUser, Content: NewMessageContentParts(
				InputText{Text: "inspect this"}, InputImage{ImageURL: "data:image/png;base64,YWJj"},
			)},
			UnknownInputItem{Raw: json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"I will inspect it."}]}`)},
			UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"toolu-previous","name":"read_file","arguments":"{\"path\":\"a.go\"}"}`)},
			InputFunctionCallOutput{CallID: "toolu-previous", Output: NewToolOutputText("package main")},
		),
		Tools:             []ResponseTool{FunctionTool{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ContextManagement: []ContextManagementItem{{Type: "compaction", CompactThreshold: 51200}},
	}
	response, err := provider.CreateResponse(context.Background(), request, profile)
	if err != nil {
		t.Fatalf("CreateResponse: %v", err)
	}
	if response.ID != "msg-1" || len(functionCalls(response.Output)) != 1 {
		t.Fatalf("normalized response = %#v", response)
	}
	if response.Usage.InputTokens != 16 || response.Usage.InputTokensDetails.CachedTokens != 3 || response.Usage.InputTokensDetails.CacheCreationTokens != 2 || response.Usage.TotalTokens != 21 {
		t.Fatalf("usage = %#v", response.Usage)
	}
}

func TestAnthropicMessagesStreamsTextAndToolDeltas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request["stream"] != true {
			t.Errorf("stream = %v", request["stream"])
		}
		if request["model"] != "claude-stream-override" {
			t.Errorf("model = %v", request["model"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`event: message_start` + "\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-stream\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":5}}}\n\n",
			`event: content_block_start` + "\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			`event: content_block_delta` + "\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n",
			`event: content_block_stop` + "\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			`event: message_delta` + "\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n",
			`event: message_stop` + "\ndata: {\"type\":\"message_stop\"}\n\n",
		} {
			_, _ = fmt.Fprint(w, event)
		}
	}))
	defer server.Close()
	provider := newAnthropicMessagesProvider("provider-c", "anthropic-key", server.URL, server.Client())
	var deltas []string
	response, err := provider.StreamResponse(context.Background(), ResponseRequest{Model: "claude-stream-override", Input: NewResponseInputText("hi")}, ModelProfile{Model: "claude-test", MaxOutputTokens: 128}, func(event ModelStreamEvent) error {
		if event.Type == ModelStreamTextDelta {
			deltas = append(deltas, event.Delta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamResponse: %v", err)
	}
	if response.ID != "msg-stream" || response.Status != "completed" || len(deltas) != 1 || deltas[0] != "hello" {
		t.Fatalf("response=%#v deltas=%#v", response, deltas)
	}
}
