package runtime

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type stubProtocolProvider struct {
	name string
}

func (p stubProtocolProvider) Name() string { return p.name }

func (stubProtocolProvider) CreateResponse(_ context.Context, _ publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func (stubProtocolProvider) StreamResponse(_ context.Context, _ publicmodel.ModelRequest, _ publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return &publicmodel.ModelResponse{Status: "completed"}, nil
}

func stubProtocolAdapter(protocol string) publicmodel.ProtocolAdapter {
	return publicmodel.ProtocolAdapter{
		Protocol: protocol,
		NewProvider: func(name string, _ publicmodel.ProviderConfig) (publicmodel.Provider, error) {
			return stubProtocolProvider{name: name}, nil
		},
	}
}

func New(config Config) (*Core, error) {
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
