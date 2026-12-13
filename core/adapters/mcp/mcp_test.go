package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/adapters/mcp"
	"github.com/afterlune/lune/core/tool"
)

var _ mcp.ToolRegistry = (*core.Core)(nil)

type registry struct {
	mu     sync.Mutex
	groups map[string][]tool.Registration
}

func (r *registry) ReplaceToolGroup(source string, registrations []tool.Registration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(registrations) == 0 {
		delete(r.groups, source)
	} else {
		r.groups[source] = registrations
	}
	return nil
}

func (r *registry) tools() []tool.Registration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var registrations []tool.Registration
	for _, entries := range r.groups {
		registrations = append(registrations, entries...)
	}
	return registrations
}

func TestHostAdapterDiscoversRefreshesAndRevokesTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var revision atomic.Int32
	var blockCalls atomic.Bool
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		var result json.RawMessage
		switch request.Method {
		case "initialize":
			result = json.RawMessage(`{"protocolVersion":"2025-11-25","capabilities":{}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			switch revision.Load() {
			case 0:
				result = json.RawMessage(`{"tools":[{"name":"first","inputSchema":{"type":"object"}}]}`)
			case 1:
				result = json.RawMessage(`{"tools":[{"name":"second","inputSchema":{"type":"object"}}]}`)
			default:
				http.Error(w, "discovery unavailable", http.StatusServiceUnavailable)
				return
			}
		case "prompts/list":
			result = json.RawMessage(`{"prompts":[{"name":"summary","arguments":[]}]}`)
		case "resources/read":
			result = json.RawMessage(`{"contents":[{"uri":"urn:test","mimeType":"text/plain","text":"from resource"}]}`)
		case "tools/call":
			if blockCalls.Load() {
				close(entered)
				<-req.Context().Done()
				return
			}
			result = json.RawMessage(`{"content":[{"type":"text","text":"from tool"}]}`)
		default:
			t.Errorf("unexpected MCP method %q", request.Method)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
	}))
	defer srv.Close()
	registry := &registry{groups: make(map[string][]tool.Registration)}
	manager, err := mcp.New(mcp.Options{
		Workspace: t.TempDir(), StateDir: filepath.Join(t.TempDir(), "state"), Tools: registry,
		Servers:        map[string]mcp.ServerConfig{"engram": {Transport: mcp.StreamableHTTP, URL: srv.URL}},
		RestoreEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(ctx)
	if failures := manager.RestoreEnabled(); len(failures) != 0 || len(registry.tools()) != 0 {
		t.Fatalf("fresh explicit adapter restored tools: %v", failures)
	}
	checkTool := func(want string) tool.Tool {
		t.Helper()
		entries := registry.tools()
		if len(entries) != 1 || !strings.Contains(entries[0].Tool.Definition().Name, want) || entries[0].Metadata.Category.Name != "mcp:engram" {
			t.Fatalf("registered tools=%#v, want %q in mcp:engram", entries, want)
		}
		return entries[0].Tool
	}
	if err := manager.Enable("engram"); err != nil {
		t.Fatal(err)
	}
	checkTool("first")
	prompts, err := manager.ListPrompts(ctx, "engram")
	if err != nil || len(prompts) != 1 || prompts[0].Name != "summary" {
		t.Fatalf("prompts=%#v error=%v", prompts, err)
	}
	resource, err := manager.ReadResource(ctx, "engram", "urn:test")
	if err != nil || resource == nil || len(resource.Items) != 1 {
		t.Fatalf("resource=%#v error=%v", resource, err)
	}
	revision.Store(1)
	if err := manager.Enable("engram"); err != nil {
		t.Fatal(err)
	}
	checkTool("second")
	revision.Store(2)
	if err := manager.Enable("engram"); err == nil {
		t.Fatal("failed refresh was reported as successful")
	}
	if result := checkTool("second").Run(ctx, json.RawMessage("{}")); result.Err != nil || result.ModelOutput == nil {
		t.Fatalf("old tool unusable after failed refresh: %#v", result)
	}
	blockCalls.Store(true)
	tool := checkTool("second")
	callDone := make(chan error, 1)
	go func() { callDone <- tool.Run(ctx, json.RawMessage("{}")).Err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("tool call did not reach the server")
	}
	var wait sync.WaitGroup
	for range 2 {
		wait.Go(func() {
			if err := manager.Close(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	select {
	case err := <-callDone:
		if !errors.Is(err, mcp.ErrServerLifecycleChanged) {
			t.Fatalf("in-flight tool returned %v after close", err)
		}
	case <-ctx.Done():
		t.Fatal("closing MCP left the tool call running")
	}
	if entries := registry.tools(); len(entries) != 0 {
		t.Fatalf("tools remain after close: %#v", entries)
	}
}
