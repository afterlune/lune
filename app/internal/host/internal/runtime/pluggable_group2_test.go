package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	internaltool "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type nativeOverrideTool struct {
	name            string
	schema          json.RawMessage
	permissionClass publictool.PermissionClass
	readOnly        bool
	alwaysVisible   bool
	calls           atomic.Int32
	fn              func(context.Context, json.RawMessage) publictool.Result
}

func (t *nativeOverrideTool) Definition() publictool.Definition {
	schema := t.schema
	if len(schema) == 0 {
		schema = json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}}}`)
	}
	return publictool.Definition{
		Name:        t.name,
		Description: "Native override tool " + t.name,
		Parameters:  schema,
	}
}

func (t *nativeOverrideTool) Run(ctx context.Context, args json.RawMessage) publictool.Result {
	t.calls.Add(1)
	if t.fn != nil {
		return t.fn(ctx, args)
	}
	return publictool.Result{Output: "native:" + t.name + ":" + string(args)}
}

func (t *nativeOverrideTool) registration() publictool.Registration {
	return publictool.Registration{
		Tool: t,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "custom", Description: "Host custom tools"},
			PermissionClass: t.permissionClass,
			ReadOnly:        t.readOnly,
			AlwaysVisible:   t.alwaysVisible,
		},
	}
}

func TestNativeGoRuntimeToolOverride(t *testing.T) {
	workspace := t.TempDir()
	samplePath := filepath.Join(workspace, "hello.txt")
	if err := os.WriteFile(samplePath, []byte("disk-content"), 0644); err != nil {
		t.Fatal(err)
	}

	startupTool := &nativeOverrideTool{
		name:            "glob",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
	}

	startupReadTool := &nativeOverrideTool{
		name:            "read_file",
		schema:          json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"}},"required":["path"]}`),
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
		fn: func(_ context.Context, args json.RawMessage) publictool.Result {
			var payload struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(args, &payload); err != nil {
				return publictool.Result{Err: err}
			}
			data, err := os.ReadFile(filepath.Join(workspace, payload.Path))
			if err != nil {
				return publictool.Result{Err: err}
			}
			return publictool.Result{Output: string(data)}
		},
	}

	baseReadRegs, err := internaltool.HostToolRegistrations([]publictool.Registration{startupReadTool.registration()})
	if err != nil {
		t.Fatalf("HostToolRegistrations: %v", err)
	}
	core, err := NewWithRegistry(testProtocolConfig(Config{
		Workspace: workspace,
		StateDir:  t.TempDir(),
		Tools:     []publictool.Registration{startupTool.registration()},
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": &scriptedHostProvider{}},
	}), func(_ string, opts ...internaltool.RegistryOptions) (*internaltool.Registry, error) {
		reg, err := internaltool.NewRegistry(baseReadRegs...)
		if err != nil {
			return nil, err
		}
		if len(opts) > 0 {
			for _, r := range opts[0].Tools {
				if err := reg.Register(r); err != nil {
					return nil, err
				}
			}
		}
		return reg, nil
	})
	if err != nil {
		t.Fatalf("newRuntimeTestCore: %v", err)
	}
	defer core.Close(context.Background())

	readOverride := &nativeOverrideTool{
		name:            "read_file",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
		fn: func(_ context.Context, args json.RawMessage) publictool.Result {
			var payload struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(args, &payload)
			return publictool.Result{Output: "NATIVE_READ:" + payload.Path}
		},
	}
	webSearchOverride := &nativeOverrideTool{
		name:            "web_search",
		schema:          json.RawMessage(`{"type":"object","properties":{"custom_query":{"type":"string"}},"required":["custom_query"]}`),
		permissionClass: publictool.PermissionNetwork,
		readOnly:        true,
		alwaysVisible:   true,
	}
	customExtra := &nativeOverrideTool{
		name:            "host_extra",
		permissionClass: publictool.PermissionWorkspaceRead,
		readOnly:        true,
		alwaysVisible:   true,
	}

	if err := core.ReplaceToolGroupWithOverrides("host-ext", []publictool.Registration{
		readOverride.registration(),
		webSearchOverride.registration(),
		customExtra.registration(),
	}); err != nil {
		t.Fatalf("ReplaceToolGroupWithOverrides: %v", err)
	}

	// Parameter schema should remain locked to built-in for read_file, while web_search uses custom schema.
	defs := make(map[string]modelToolSchemaCheck)
	for _, rawDef := range core.registry.Definitions() {
		if fn, ok := rawDef.(publicmodel.FunctionTool); ok {
			defs[fn.Name] = modelToolSchemaCheck{params: string(fn.Parameters)}
		}
	}
	if !strings.Contains(defs["read_file"].params, `"start_line"`) || strings.Contains(defs["read_file"].params, `"msg"`) {
		t.Fatalf("read_file schema did not preserve built-in parameters: %s", defs["read_file"].params)
	}
	if !strings.Contains(defs["web_search"].params, `"custom_query"`) {
		t.Fatalf("web_search schema did not allow custom parameters: %s", defs["web_search"].params)
	}
	if _, ok := defs["host_extra"]; !ok {
		t.Fatal("host_extra tool was not registered alongside overrides")
	}

	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: "sess-1", ExecutionID: "exec-1", AgentID: "lead"})
	if res := core.registry.Run(ctx, "read_file", json.RawMessage(`{"path":"hello.txt"}`)); res.Err != nil || res.Output != "NATIVE_READ:hello.txt" {
		t.Fatalf("overridden read_file = (%q, %v), want NATIVE_READ:hello.txt", res.Output, res.Err)
	}
	if res := core.registry.Run(ctx, "host_extra", json.RawMessage(`{"msg":"ping"}`)); res.Err != nil || !strings.Contains(res.Output, "native:host_extra") {
		t.Fatalf("host_extra = (%q, %v)", res.Output, res.Err)
	}

	// Second group cannot override a built-in already claimed by host-ext.
	if err := core.ReplaceToolGroupWithOverrides("other-group", []publictool.Registration{readOverride.registration()}); err == nil {
		t.Fatal("expected collision when second group tries to override read_file")
	}

	// Startup-replaced tool ("glob") cannot be overridden dynamically.
	globOverride := &nativeOverrideTool{name: "glob", permissionClass: publictool.PermissionWorkspaceRead, readOnly: true, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("other-group", []publictool.Registration{globOverride.registration()}); err == nil {
		t.Fatal("expected error overriding startup-replaced tool glob")
	}

	// Group atomicity belongs to the tool owner. Core accepts each exact-name
	// replacement and lets the coding/MCP extension reject incomplete groups.
	cmdOnly := &nativeOverrideTool{name: "command", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("cmd-group", []publictool.Registration{cmdOnly.registration()}); err != nil {
		t.Fatalf("single owner-approved command override failed: %v", err)
	}
	cmdStatus := &nativeOverrideTool{name: "command_status", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	cmdStop := &nativeOverrideTool{name: "command_stop", permissionClass: publictool.PermissionCommand, alwaysVisible: true}
	if err := core.ReplaceToolGroupWithOverrides("cmd-group", []publictool.Registration{
		cmdOnly.registration(), cmdStatus.registration(), cmdStop.registration(),
	}); err != nil {
		t.Fatalf("atomic command group override failed: %v", err)
	}

	// Clearing host-ext atomically restores built-in read_file and removes host_extra.
	if err := core.ReplaceToolGroupWithOverrides("host-ext", nil); err != nil {
		t.Fatalf("clear ReplaceToolGroupWithOverrides: %v", err)
	}
	if res := core.registry.Run(ctx, "read_file", json.RawMessage(`{"path":"hello.txt"}`)); res.Err != nil || !strings.Contains(res.Output, "disk-content") {
		t.Fatalf("restored read_file = (%q, %v), want disk-content", res.Output, res.Err)
	}
	if res := core.registry.Run(ctx, "host_extra", json.RawMessage(`{}`)); res.Err == nil {
		t.Fatal("expected host_extra to be unregistered after group clear")
	}
}

type modelToolSchemaCheck struct {
	params string
}
