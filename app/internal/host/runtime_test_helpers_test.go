package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func loadRuntimeTestProject(t *testing.T, workspace string) *projectconfig.ProjectConfig {
	t.Helper()
	loaded, err := projectconfig.Load(filepath.Join(workspace, projectconfig.FileName))
	if err != nil {
		t.Fatalf("load workspace project config: %v", err)
	}
	return &loaded.ProjectConfig
}

type stubProtocolProvider struct {
	name                string
	protocol            string
	baseURL             string
	localCompactionOnly bool
}

func (p stubProtocolProvider) ProtocolCapabilities() publicmodel.ProtocolCapabilities {
	if p.protocol != "responses" || p.localCompactionOnly {
		return publicmodel.ProtocolCapabilities{}
	}
	return publicmodel.ProtocolCapabilities{Compaction: publicmodel.CompactionSupport{Explicit: true, InlineMinimum: 1000}}
}

func (p stubProtocolProvider) Name() string { return p.name }

func (p stubProtocolProvider) isLocalHTTP() bool {
	return strings.HasPrefix(p.baseURL, "http://127.0.0.1:") || strings.HasPrefix(p.baseURL, "http://localhost:")
}

func (p stubProtocolProvider) doPost(ctx context.Context, path string, req publicmodel.ModelRequest, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.baseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
			return nil, publicmodel.ErrCompactionUnsupported
		}
		return nil, fmt.Errorf("%s status %d", p.name, resp.StatusCode)
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		if p.protocol == "anthropic-messages" {
			return p.readAnthropicSSE(resp.Body, req.Model, emit)
		}
		return p.readResponsesSSE(resp.Body, emit)
	}
	var out publicmodel.ModelResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p stubProtocolProvider) readResponsesSSE(body io.Reader, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var envelope struct {
			Type        string                     `json:"type"`
			ItemID      string                     `json:"item_id"`
			OutputIndex *int                       `json:"output_index"`
			Delta       string                     `json:"delta"`
			Response    *publicmodel.ModelResponse `json:"response"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			continue
		}
		switch envelope.Type {
		case "response.output_text.delta":
			if emit != nil {
				if err := emit(publicmodel.ModelStreamEvent{
					Type:        publicmodel.ModelStreamTextDelta,
					ItemID:      envelope.ItemID,
					OutputIndex: envelope.OutputIndex,
					Delta:       envelope.Delta,
				}); err != nil {
					return nil, err
				}
			}
		case "response.failed":
			code := "stream_failed"
			msg := "stream failed"
			if envelope.Response != nil && envelope.Response.Error != nil {
				if envelope.Response.Error.Code != "" {
					code = envelope.Response.Error.Code
				}
				if envelope.Response.Error.Message != "" {
					msg = envelope.Response.Error.Message
				}
			}
			respErr := &publicmodel.ResponseError{Code: code, Message: msg}
			if envelope.Response != nil && envelope.Response.Error != nil {
				respErr = envelope.Response.Error
			}
			if emit != nil {
				if err := emit(publicmodel.ModelStreamEvent{
					Type:     publicmodel.ModelStreamFailed,
					Response: envelope.Response,
					Error:    respErr,
				}); err != nil {
					return nil, err
				}
			}
			return nil, &publicmodel.RequestError{
				Category: publicmodel.ErrorUnavailable,
				Code:     code,
				Cause:    errors.New(msg),
			}
		case "response.completed":
			if envelope.Response != nil {
				if emit != nil {
					if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: envelope.Response}); err != nil {
						return nil, err
					}
				}
				return envelope.Response, nil
			}
		default:
			if envelope.Response != nil {
				if emit != nil {
					if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: envelope.Response}); err != nil {
						return nil, err
					}
				}
				return envelope.Response, nil
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func (p stubProtocolProvider) readAnthropicSSE(body io.Reader, defaultModel string, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var id, modelName string
	var text strings.Builder
	var usage publicmodel.ResponseUsage
	modelName = defaultModel
	for scanner.Scan() {
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var env struct {
			Type    string `json:"type"`
			Message struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage struct {
					InputTokens int `json:"input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			continue
		}
		switch env.Type {
		case "message_start":
			id = env.Message.ID
			if env.Message.Model != "" {
				modelName = env.Message.Model
			}
			usage.InputTokens = int64(env.Message.Usage.InputTokens)
		case "content_block_delta":
			if env.Delta.Type == "text_delta" {
				text.WriteString(env.Delta.Text)
				if emit != nil {
					idx := 0
					if err := emit(publicmodel.ModelStreamEvent{
						Type:        publicmodel.ModelStreamTextDelta,
						ItemID:      id,
						OutputIndex: &idx,
						Delta:       env.Delta.Text,
					}); err != nil {
						return nil, err
					}
				}
			}
		case "message_delta":
			usage.OutputTokens = int64(env.Usage.OutputTokens)
		case "message_stop":
			usage.TotalTokens = usage.InputTokens + usage.OutputTokens
			reply := &publicmodel.ModelResponse{
				ID:     id,
				Status: "completed",
				Model:  modelName,
				Output: []publicmodel.ResponseOutputItem{
					publicmodel.OutputMessage{
						Role:    publicmodel.RoleAssistant,
						Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: text.String()}},
					},
				},
				Usage: usage,
			}
			if emit != nil {
				if err := emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: reply}); err != nil {
					return nil, err
				}
			}
			return reply, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func (p stubProtocolProvider) endpointPath() string {
	if p.protocol == "anthropic-messages" {
		return "/v1/messages"
	}
	return "/responses"
}

func (p stubProtocolProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	if p.isLocalHTTP() {
		return p.doPost(ctx, p.endpointPath(), req, nil)
	}
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func (p stubProtocolProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	if p.isLocalHTTP() {
		req.Stream = true
		return p.doPost(ctx, p.endpointPath(), req, emit)
	}
	reply, err := p.CreateResponse(ctx, req, prof)
	if err == nil && emit != nil {
		err = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: reply})
	}
	return reply, err
}

func (p stubProtocolProvider) CompactResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	if p.isLocalHTTP() {
		return p.doPost(ctx, "/responses/compact", req, nil)
	}
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func stubProtocolAdapter(protocol string) publicmodel.ProtocolAdapter {
	var caps publicmodel.ProtocolCapabilities
	if protocol == "responses" {
		caps.Compaction = publicmodel.CompactionSupport{Explicit: true, InlineMinimum: 1000}
	}
	return publicmodel.ProtocolAdapter{
		Protocol:     protocol,
		Capabilities: caps,
		NewProvider: func(name string, cfg publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return stubProtocolProvider{name: name, protocol: protocol, baseURL: cfg.BaseURL}, nil
		},
	}
}

type testStateDirStores struct {
	sessions *storageMemory.SessionStore
	leases   *storageMemory.LeaseGuard
}

var (
	testStateStoresMu sync.Mutex
	testStateStores   = make(map[string]testStateDirStores)
)

func sharedStoresForStateDir(stateDir string) testStateDirStores {
	key := stateDir
	if abs, err := filepath.Abs(stateDir); err == nil {
		key = filepath.Clean(abs)
	}
	testStateStoresMu.Lock()
	defer testStateStoresMu.Unlock()
	stores, ok := testStateStores[key]
	if !ok {
		stores = testStateDirStores{
			sessions: storageMemory.NewSessionStore(),
			leases:   storageMemory.NewLeaseGuard(),
		}
		testStateStores[key] = stores
	}
	return stores
}

func newTestCore(config Config) (*Core, error) {
	if config.StateDir != "" && (config.SessionStore == nil || config.LeaseGuard == nil) {
		stores := sharedStoresForStateDir(config.StateDir)
		if config.SessionStore == nil {
			config.SessionStore = stores.sessions
		}
		if config.LeaseGuard == nil {
			config.LeaseGuard = stores.leases
		}
	}
	return New(config)
}

func subscribeTestEvents(t *testing.T, client *Core, sessionID string) <-chan Event {
	t.Helper()
	runtime, err := client.OpenSessionRuntime(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	cursor, err := client.events.LatestRuntimeEventCursor(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("LatestRuntimeEventCursor: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events, err := runtime.SubscribeEvents(ctx, cursor)
	if err != nil {
		cancel()
		t.Fatalf("SubscribeEvents: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		for range events {
		}
	})
	return events
}

func lastTestResult(t *testing.T, client *Core, sessionID string) TurnResult {
	t.Helper()
	view, err := (&SessionRuntime{core: client, sessionID: sessionID}).ControlView(t.Context())
	if err != nil || view.LastResult == nil || view.State.Task.Status != TaskIdle {
		t.Fatalf("expected idle session with a receipt, got %+v, %v", view.State.Task, err)
	}
	return *view.LastResult
}

func interruptTestTask(t *testing.T, client *Core, sessionID string) bool {
	t.Helper()
	state, ok := client.runningTask(sessionID)
	if !ok || state.ExecutionID == "" {
		return false
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	accepted, err := runtime.Interrupt(context.Background(), state.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func textResponse(text string) *publicmodel.ModelResponse {
	return &publicmodel.ModelResponse{
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputMessage{
				Role:    publicmodel.RoleAssistant,
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: text}},
			},
		},
	}
}

func runtimeTestConfig(workspace, stateDir string, provider publicmodel.Provider) Config {
	return Config{
		Workspace: workspace, StateDir: stateDir,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
	}
}

type hostEchoTool struct {
	mu           sync.Mutex
	invocationID string
	calls        int
}

func (t *hostEchoTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name: "host_echo", Description: "Echo text from the host runtime.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *hostEchoTool) Run(ctx context.Context, _ json.RawMessage) publictool.Result {
	t.mu.Lock()
	t.calls++
	t.invocationID = publictool.InvocationID(ctx)
	t.mu.Unlock()
	return publictool.Result{Output: "host tool result"}
}

func newProgrammaticCore(t *testing.T, provider publicmodel.Provider, hostTools ...publictool.Registration) *Core {
	t.Helper()
	workspace, stateDir := t.TempDir(), t.TempDir()
	client, err := newRuntimeTestCore(Config{
		Workspace: workspace, StateDir: stateDir,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
		Tools:          hostTools,
	})
	if err != nil {
		t.Fatalf("New programmatic Core: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(context.Background()); err != nil {
			t.Errorf("close Core: %v", err)
		}
	})
	return client
}

func testProtocolConfig(config Config) Config {
	config.ProtocolAdapters = append([]publicmodel.ProtocolAdapter{stubProtocolAdapter("responses"), stubProtocolAdapter("anthropic-messages")}, config.ProtocolAdapters...)
	if config.ModelConfig == nil && config.ProjectConfig == nil {
		config.ModelConfig = &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"test": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"test": {Provider: "test", Model: "test-model"}},
			DefaultProfile: "test",
		}
	}
	return config
}

func newRuntimeTestCore(config Config) (*Core, error) { return newTestCore(testProtocolConfig(config)) }
