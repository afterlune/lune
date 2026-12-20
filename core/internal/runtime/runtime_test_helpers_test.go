package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	publictool "github.com/afterlune/lune/core/tool"
)

type stubProtocolProvider struct {
	name    string
	baseURL string
}

func (p stubProtocolProvider) Name() string { return p.name }

func (p stubProtocolProvider) isLocalHTTP() bool {
	return strings.HasPrefix(p.baseURL, "http://127.0.0.1:") || strings.HasPrefix(p.baseURL, "http://localhost:")
}

func (p stubProtocolProvider) doPost(ctx context.Context, path string, req publicmodel.ModelRequest) (*publicmodel.ModelResponse, error) {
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
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
		for scanner.Scan() {
			line := scanner.Text()
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var envelope struct {
					Type     string                     `json:"type"`
					Response *publicmodel.ModelResponse `json:"response"`
				}
				if json.Unmarshal([]byte(data), &envelope) == nil && envelope.Response != nil {
					return envelope.Response, nil
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	var out publicmodel.ModelResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (p stubProtocolProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	if p.isLocalHTTP() {
		return p.doPost(ctx, "/responses", req)
	}
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func (p stubProtocolProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	reply, err := p.CreateResponse(ctx, req, prof)
	if err == nil && emit != nil {
		err = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: reply})
	}
	return reply, err
}

func (p stubProtocolProvider) CompactResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	if p.isLocalHTTP() {
		return p.doPost(ctx, "/responses/compact", req)
	}
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func stubProtocolAdapter(protocol string) publicmodel.ProtocolAdapter {
	var caps publicmodel.ProtocolCapabilities
	if protocol == "responses" {
		caps.ServerCompaction = true
	}
	return publicmodel.ProtocolAdapter{
		Protocol:     protocol,
		Capabilities: caps,
		NewProvider: func(name string, cfg publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return stubProtocolProvider{name: name, baseURL: cfg.BaseURL}, nil
		},
	}
}

type testStateDirStores struct {
	sessions *storageMemory.SessionStore
	graphs   *storageMemory.GraphStore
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
			graphs:   storageMemory.NewGraphStore(),
		}
		testStateStores[key] = stores
	}
	return stores
}

func New(config Config) (*Core, error) {
	if config.StateDir != "" && (config.SessionStore == nil || config.GraphStore == nil) {
		stores := sharedStoresForStateDir(config.StateDir)
		if config.SessionStore == nil {
			config.SessionStore = stores.sessions
		}
		if config.GraphStore == nil {
			config.GraphStore = stores.graphs
		}
	}
	return NewWithRegistry(config, func(_ string, opts ...tool.RegistryOptions) (*tool.Registry, error) {
		var tools []tool.ToolRegistration
		if len(opts) > 0 {
			tools = opts[0].Tools
		}
		return tool.NewRegistry(tools...)
	})
}

func subscribeTestEvents(t *testing.T, client *Core, sessionID string) <-chan Event {
	t.Helper()
	runtime, err := client.OpenSessionRuntime(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("OpenSessionRuntime: %v", err)
	}
	cursor, err := client.sessions.LatestRuntimeEventCursor(context.Background(), sessionID)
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

func interruptTestTask(t *testing.T, client *Core, sessionID string) bool {
	t.Helper()
	state, ok := client.StateForSession(sessionID)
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
	return config
}

func newRuntimeTestCore(config Config) (*Core, error) { return New(testProtocolConfig(config)) }
