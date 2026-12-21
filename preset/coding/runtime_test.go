package coding

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/ext/mcp"
)

type stubProvider struct{}

func (stubProvider) Name() string { return "stub" }

func (stubProvider) CreateResponse(context.Context, model.ModelRequest, model.ModelProfile) (*model.ModelResponse, error) {
	return &model.ModelResponse{}, nil
}

func (stubProvider) StreamResponse(context.Context, model.ModelRequest, model.ModelProfile, func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return &model.ModelResponse{}, nil
}

func testProjectWithProvider() (core.ProjectConfig, map[string]model.Provider) {
	project := core.DefaultProjectConfig()
	project.Models.Providers = map[string]model.ProviderConfig{"stub": {Protocol: "responses"}}
	project.Models.Profiles = map[string]model.ModelProfile{"main": {Provider: "stub", Model: "stub"}}
	project.Models.DefaultProfile = "main"
	return project, map[string]model.Provider{"stub": stubProvider{}}
}

type closeRecorderHook struct {
	name   string
	events *[]string
}

func (e *closeRecorderHook) hook() ext.ShutdownHook {
	return ext.ShutdownHook{
		Name: e.name,
		Close: func(context.Context) error {
			*e.events = append(*e.events, e.name)
			return nil
		},
	}
}

func TestMemoryConfigDisabledExcludesEngram(t *testing.T) {
	servers := map[string]mcp.ServerConfig{
		"engram": {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:1"},
		"docs":   {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:2"},
	}
	project, providers := testProjectWithProvider()

	rtEnabled, err := New(Config{
		Config: core.Config{
			Workspace:      t.TempDir(),
			StateDir:       t.TempDir(),
			ProjectConfig:  &project,
			ModelProviders: providers,
		},
		MCPServers: servers,
		Memory:     mcp.MemoryConfig{Disabled: false},
	})
	if err != nil {
		t.Fatalf("New enabled: %v", err)
	}
	defer rtEnabled.Close(context.Background())
	if got := len(rtEnabled.MCPServers()); got != 2 {
		t.Fatalf("enabled MCPServers = %d, want 2", got)
	}

	rtDisabled, err := New(Config{
		Config: core.Config{
			Workspace:      t.TempDir(),
			StateDir:       t.TempDir(),
			ProjectConfig:  &project,
			ModelProviders: providers,
		},
		MCPServers: servers,
		Memory:     mcp.MemoryConfig{Disabled: true},
	})
	if err != nil {
		t.Fatalf("New disabled: %v", err)
	}
	defer rtDisabled.Close(context.Background())
	statuses := rtDisabled.MCPServers()
	if len(statuses) != 1 || statuses[0].Name != "docs" {
		t.Fatalf("disabled MCPServers = %#v, want [docs]", statuses)
	}
}

func TestRestoreEnabledMCPIsOptIn(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	statePath := filepath.Join(stateDir, "mcp-enabled.json")
	if err := os.WriteFile(statePath, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	project, providers := testProjectWithProvider()
	servers := map[string]mcp.ServerConfig{
		"docs": {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:1"},
	}

	rt, err := New(Config{
		Config:     core.Config{Workspace: workspace, StateDir: stateDir, ProjectConfig: &project, ModelProviders: providers},
		MCPServers: servers,
	})
	if err != nil {
		t.Fatalf("New default restore: %v", err)
	}
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if data, err := os.ReadFile(statePath); err != nil || string(data) != "not json" {
		t.Fatalf("default restore mutated state file: data=%q err=%v", data, err)
	}

	_, err = New(Config{
		Config:            core.Config{Workspace: workspace, StateDir: stateDir, ProjectConfig: &project, ModelProviders: providers},
		MCPServers:        servers,
		RestoreEnabledMCP: true,
	})
	if err == nil {
		t.Fatal("opt-in RestoreEnabledMCP accepted malformed state file")
	}
}

func TestReloadProjectConfigUpdatesMCPServers(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	project, providers := testProjectWithProvider()
	var closedOrder []string
	rt, err := New(Config{
		Config: core.Config{
			Workspace:      workspace,
			StateDir:       stateDir,
			ProjectConfig:  &project,
			ModelProviders: providers,
			ShutdownHooks:  []ext.ShutdownHook{(&closeRecorderHook{name: "storage", events: &closedOrder}).hook()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	next := project
	rawMCP, err := mcp.EncodeServers(map[string]mcp.ServerConfig{
		"docs": {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	next.Extensions = map[string]json.RawMessage{
		mcp.ConfigKey: rawMCP,
	}
	res, err := rt.ReloadProjectConfig(context.Background(), next, "")
	if err != nil {
		t.Fatalf("ReloadProjectConfig: %v", err)
	}
	if !res.Reloaded || res.MCPPending {
		t.Fatalf("ReloadProjectConfig = %#v, want Reloaded=true MCPPending=false", res)
	}
	servers := rt.MCPServers()
	if len(servers) != 1 || servers[0].Name != "docs" {
		t.Fatalf("MCPServers after reload = %#v, want [docs]", servers)
	}
	session, err := rt.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	sr, err := rt.OpenSessionRuntime(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer sr.Close(context.Background())
	if _, err := rt.ListMCPPrompts(context.Background(), sr, "docs"); err == nil {
		t.Fatal("expected error listing prompts from disabled server")
	}
	if err := rt.DisableMCPServer("missing"); err != nil {
		t.Fatalf("DisableMCPServer: %v", err)
	}
	if err := rt.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "mcp-enabled.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected mcp-enabled.json without RestoreEnabledMCP: %v", err)
	}
	if len(closedOrder) != 1 || closedOrder[0] != "storage" {
		t.Fatalf("closedOrder = %v, want [storage]", closedOrder)
	}
}
