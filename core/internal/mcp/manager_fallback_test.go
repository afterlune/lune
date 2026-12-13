package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/mcpapi"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestStdioOverrideRecoversAfterProcessExitWithoutToolCall(t *testing.T) {
	workspace := t.TempDir()
	marker := filepath.Join(workspace, "exit-on-first-discovery")
	if err := os.WriteFile(marker, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	changes := make(chan mcpapi.OverrideChange, 4)
	manager, err := NewManager(Options{
		Workspace: workspace, StateDir: t.TempDir(),
		ReplaceTools:         func(string, []publictool.Registration) error { return nil },
		ReplaceToolOverrides: func(string, string, []publictool.Registration) error { return nil },
		OnOverrideChange:     func(change mcpapi.OverrideChange) { changes <- change },
		Servers: map[string]projectconfig.MCPServerConfig{"local": {
			Transport: projectconfig.MCPTransportStdio, Command: os.Args[0],
			Args:          []string{"-test.run=^TestMCPStdioHelper$"},
			Env:           map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_EXIT_MARKER": marker},
			ToolOverrides: map[string]string{"web_search": "echo"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("local"); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"builtin", "mcp"} {
		select {
		case change := <-changes:
			if change.Implementation != expected {
				t.Fatalf("override changed to %q, want %q", change.Implementation, expected)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("timed out waiting for %q", expected)
		}
	}
}

func TestHTTPOverrideFallsBackAndRecoversWithoutRepeatingCall(t *testing.T) {
	var offline atomic.Bool
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Error(err)
			return
		}
		if message.Method == "tools/call" {
			calls.Add(1)
		}
		if offline.Load() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch message.Method {
		case "initialize":
			writeTestRPC(writer, message.ID, map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(writer, message.ID, map[string]any{"tools": []any{
				map[string]any{"name": "search", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			writeTestRPC(writer, message.ID, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "search result"}},
			})
		default:
			t.Errorf("unexpected MCP method %q", message.Method)
		}
	}))
	defer server.Close()
	workspace := t.TempDir()
	registry, err := tool.NewDefaultRegistry(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	changes := make(chan mcpapi.OverrideChange, 10)
	manager, err := NewManager(Options{
		Workspace: workspace, StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		ReplaceToolOverrides: func(name, source string, registrations []publictool.Registration) error {
			converted, err := tool.MCPToolRegistrations(registrations)
			if err != nil {
				return err
			}
			return registry.ReplaceMCPGroup(name, source, converted)
		},
		OnOverrideChange: func(change mcpapi.OverrideChange) { changes <- change },
		Servers: map[string]projectconfig.MCPServerConfig{"web": {
			Transport: projectconfig.MCPTransportStreamableHTTP, URL: server.URL,
			ToolOverrides: map[string]string{"web_search": "search"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	waitChange := func(implementation, reason string) {
		t.Helper()
		select {
		case change := <-changes:
			if change.Implementation != implementation || change.Reason != reason || change.Server != "web" ||
				len(change.Tools) != 1 || change.Tools[0] != "web_search" {
				t.Fatalf("unexpected override event: %#v", change)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s/%s", implementation, reason)
		}
	}

	offline.Store(true)
	if err := manager.Enable("web"); err == nil || !strings.Contains(err.Error(), "using built-in tools") {
		t.Fatalf("enable offline: %v", err)
	}
	waitChange("builtin", "startup_failed")
	offline.Store(false)
	waitChange("mcp", "recovered")
	offline.Store(true)
	result := registry.Run(t.Context(), "web_search", json.RawMessage(`{}`))
	if result.Err == nil || !strings.Contains(result.Err.Error(), "result may be unknown") {
		t.Fatalf("offline call: %#v", result)
	}
	waitChange("builtin", "connection_lost")
	if status := manager.List()[0]; status.OverrideImplementation != "builtin" || !status.Retrying || status.LastError == "" {
		t.Fatalf("fallback status: %#v", status)
	}
	if calls.Load() != 1 {
		t.Fatalf("tool request was replayed: %d calls", calls.Load())
	}
	offline.Store(false)
	waitChange("mcp", "recovered")
	result = registry.Run(t.Context(), "web_search", json.RawMessage(`{}`))
	if result.Err != nil || result.ModelOutput == nil || !strings.Contains(outputText(*result.ModelOutput), "search result") {
		t.Fatalf("recovered call: %#v", result)
	}
	offline.Store(true)
	_ = registry.Run(t.Context(), "web_search", json.RawMessage(`{}`))
	waitChange("builtin", "connection_lost")
	if err := manager.Disable("web"); err != nil {
		t.Fatal(err)
	}
	waitChange("builtin", "disabled")
	if status := manager.List()[0]; status.Enabled || status.Retrying {
		t.Fatalf("pending retry after disable: %#v", status)
	}
}
