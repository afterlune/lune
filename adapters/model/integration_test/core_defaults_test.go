package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	modeladapters "github.com/afterlune/lune/adapters/model"
	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/adapters/model/anthropic"
	"github.com/afterlune/lune/core/adapters/mcp"
	"github.com/afterlune/lune/adapters/model/responses"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/tool"
)

type observedMCPManager struct {
	*mcp.Manager
	closed bool
}

type mcpToolRegistryFunc func(string, []tool.Registration) error

func (f mcpToolRegistryFunc) ReplaceToolGroup(source string, registrations []tool.Registration) error {
	return f(source, registrations)
}

func (m *observedMCPManager) Close(ctx context.Context) error {
	m.closed = true
	return m.Manager.Close(ctx)
}

func TestCoreDefaultAssemblyAndStartupOverrides(t *testing.T) {
	ctx := t.Context()
	project := core.DefaultProjectConfig()
	project.Models = model.Config{
		Providers: map[string]model.ProviderConfig{
			"host":  {Protocol: responses.Protocol, BaseURL: "https://responses.example"},
			"other": {Protocol: anthropic.Protocol, BaseURL: "https://messages.example"},
		},
		Profiles: map[string]model.ModelProfile{
			"main":      {Provider: "host", Model: "one"},
			"secondary": {Provider: "other", Model: "two", MaxOutputTokens: 64},
		},
		DefaultProfile: "main",
	}
	config := core.Config{Workspace: t.TempDir(), ProjectConfig: &project, ProtocolAdapters: modeladapters.Adapters()}
	client, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	if servers := client.MCPServers(); len(servers) != 1 || servers[0].Name != "engram" {
		t.Errorf("default MCP servers = %#v", servers)
	}
	if err := client.Close(ctx); err != nil {
		t.Fatal(err)
	}

	provider := &hostProvider{toolName: "read_file"}
	replacement := &hostTool{name: "read_file"}
	config.Tools = []tool.Registration{{Tool: replacement, Metadata: tool.Metadata{
		Category:        tool.Category{Name: "host", Description: "Host tools"},
		PermissionClass: tool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true,
	}}}
	var factoryCalls int
	overrides, err := modeladapters.WithOverrides([]model.ProtocolAdapter{{
		Protocol: responses.Protocol,
		NewProvider: func(name string, _ model.ProviderConfig) (model.Provider, error) {
			factoryCalls++
			return provider, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	config.ProtocolAdapters = overrides
	var manager *observedMCPManager
	config.MCPFactory = func(options core.MCPManagerOptions, publish func(string, []tool.Registration) error) (core.MCPManager, error) {
		if manager != nil {
			t.Fatal("MCP factory called again")
		}
		backend, err := mcp.New(mcp.Options{
			Workspace: options.Workspace, StateDir: options.StateDir, Servers: options.Servers,
			Tools: mcpToolRegistryFunc(publish),
		})
		if err != nil {
			return nil, err
		}
		manager = &observedMCPManager{Manager: backend}
		return manager, nil
	}

	client, err = core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	if factoryCalls != 1 || manager == nil {
		t.Fatalf("startup did not use the supplied factories: protocol calls=%d, MCP=%v", factoryCalls, manager)
	}
	retained := config.Tools[0]
	retained.Tool = &hostTool{name: "list_dir"}
	if err := client.ReplaceToolGroup("another-source", []tool.Registration{retained}); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("unrelated default tool was not retained: %v", err)
	}
	session, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("Read through the host tool")
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil || result.Status != core.TaskCompleted || replacement.calls.Load() != 1 {
		t.Fatalf("replacement tool calls=%d, status=%s, error=%v", replacement.calls.Load(), result.Status, err)
	}

	config.ProtocolAdapters[0].NewProvider = func(string, model.ProviderConfig) (model.Provider, error) {
		return nil, errors.New("changed caller's adapter slice")
	}
	changed := core.DefaultProjectConfig()
	changed.Models = project.Models
	changed.MCPServers = map[string]core.MCPServerConfig{"other": {Transport: core.MCPTransportStdio, Command: "fixture"}}
	if _, err := client.ReloadProjectConfig(ctx, changed, ""); err != nil {
		t.Fatal(err)
	}
	if servers := client.MCPServers(); len(servers) != 1 || servers[0].Name != "other" || factoryCalls != 2 {
		t.Fatalf("reload did not reuse registered factories: protocol calls=%d, MCP servers=%#v", factoryCalls, servers)
	}
	if err := client.Close(ctx); err != nil || !manager.closed {
		t.Fatalf("custom MCP closed=%t, error=%v", manager.closed, err)
	}

	config.Tools = append(config.Tools, config.Tools[0])
	if invalid, err := core.New(config); err == nil || !strings.Contains(err.Error(), "duplicate startup tool") {
		if invalid != nil {
			_ = invalid.Close(context.Background())
		}
		t.Fatalf("duplicate startup tool error = %v", err)
	}

	config.Tools = nil
	config.ProtocolAdapters = modeladapters.Adapters()
	refused := errors.New("host MCP setup failed")
	config.MCPFactory = func(core.MCPManagerOptions, func(string, []tool.Registration) error) (core.MCPManager, error) {
		return nil, refused
	}
	if invalid, err := core.New(config); !errors.Is(err, refused) {
		if invalid != nil {
			_ = invalid.Close(context.Background())
		}
		t.Fatalf("expected custom MCP factory error, got %v", err)
	}
}
