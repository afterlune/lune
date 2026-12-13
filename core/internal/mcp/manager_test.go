package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

type testRPCRequest struct {
	JSONRPC string                     `json:"jsonrpc"`
	ID      json.RawMessage            `json:"id"`
	Method  string                     `json:"method"`
	Params  map[string]json.RawMessage `json:"params"`
}

func testRegistry(t *testing.T) *tool.Registry {
	t.Helper()
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = registry.Close() })
	return registry
}

func replaceTestTools(registry *tool.Registry) func(string, []publictool.Registration) error {
	return func(source string, registrations []publictool.Registration) error {
		converted, err := tool.HostToolRegistrations(registrations)
		if err != nil {
			return err
		}
		return registry.ReplaceGroup(source, converted)
	}
}

func TestHTTPManagerRegistersToolsAndPreservesMCPResults(t *testing.T) {
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			t.Errorf("method = %q", request.Method)
		}
		if got := request.Header.Get("MCP-Protocol-Version"); got != protocolVersion {
			t.Errorf("MCP-Protocol-Version = %q", got)
		}
		if got := request.Header.Get("Accept"); !strings.Contains(got, "application/json") || !strings.Contains(got, "text/event-stream") {
			t.Errorf("Accept = %q", got)
		}
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		calls = append(calls, message.Method)
		if message.JSONRPC != "2.0" {
			t.Errorf("jsonrpc = %q", message.JSONRPC)
		}
		if got := request.Header.Get("Mcp-Method"); got != message.Method {
			t.Errorf("Mcp-Method = %q, body method = %q", got, message.Method)
		}
		switch message.Method {
		case "initialize":
			var caps map[string]json.RawMessage
			if err := json.Unmarshal(message.Params["capabilities"], &caps); err != nil {
				t.Errorf("initialize missing capabilities: %v", err)
			} else if _, exists := caps["elicitation"]; !exists {
				t.Error("client did not declare its elicitation capability")
			}
			writeTestRPC(writer, message.ID, map[string]any{
				"protocolVersion": protocolVersion,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "docs", "version": "1.0.0"},
			})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(writer, message.ID, map[string]any{
				"resultType": "complete",
				"tools": []any{map[string]any{
					"name": "echo", "description": "echo input",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
						"tenant": map[string]any{"type": "string", "x-mcp-header": "Tenant"},
					}},
					"annotations": map[string]any{"readOnlyHint": true},
				}},
			})
		case "tools/call":
			if got := request.Header.Get("Mcp-Name"); got != "echo" {
				t.Errorf("Mcp-Name = %q", got)
			}
			if got := request.Header.Get("Mcp-Param-Tenant"); got != "=?base64?5Lit5Zu9?=" {
				t.Errorf("Mcp-Param-Tenant = %q", got)
			}
			var params map[string]json.RawMessage
			_ = json.Unmarshal(mustJSON(message.Params), &params)
			writeTestRPC(writer, message.ID, map[string]any{
				"resultType": "complete",
				"content": []any{
					map[string]any{"type": "text", "text": "model-visible text"},
					map[string]any{"type": "text", "text": "user-only note", "annotations": map[string]any{"audience": []string{"user"}}},
					map[string]any{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
					map[string]any{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString([]byte{9, 8, 7}), "annotations": map[string]any{"audience": []string{"user"}}},
					map[string]any{"type": "resource_link", "name": "readme", "uri": "urn:test:readme"},
				},
				"structuredContent": map[string]any{"count": 2},
			})
		case "resources/read":
			if got := request.Header.Get("Mcp-Name"); got != "urn:test:readme" {
				t.Errorf("resource Mcp-Name = %q", got)
			}
			writeTestRPC(writer, message.ID, map[string]any{"contents": []any{map[string]any{
				"uri": "urn:test:readme", "mimeType": "text/plain", "text": "resource text",
			}}})
		default:
			t.Errorf("unexpected MCP method %q", message.Method)
		}
	}))
	defer server.Close()

	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		RestoreEnabled: true,
		Servers:        map[string]projectconfig.MCPServerConfig{"docs": {Transport: projectconfig.MCPTransportStreamableHTTP, URL: server.URL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("docs"); err != nil {
		t.Fatal(err)
	}
	definitions := registry.DefinitionsForCategory("mcp:docs")
	if len(definitions) != 1 {
		t.Fatalf("MCP definitions = %d", len(definitions))
	}
	definition, ok := definitions[0].(model.FunctionTool)
	if !ok || !strings.HasPrefix(definition.Name, "mcp__docs__echo_") {
		t.Fatalf("registered definition = %#v", definitions[0])
	}
	metadata, ok := registry.ToolMetadata(definition.Name)
	if !ok || !metadata.ReadOnly || metadata.PermissionClass != model.ToolPermissionNetwork || metadata.AlwaysVisible {
		t.Fatalf("MCP metadata = %#v, %v; MCP tools should remain deferred by default", metadata, ok)
	}
	output := registry.ExecuteCall(context.Background(), model.OutputFunctionCall{
		CallID: "call-1", Name: definition.Name, Arguments: `{"tenant":"中国"}`,
	})
	if output.CallID != "call-1" || len(output.TranscriptOnly) != 3 {
		t.Fatalf("tool result transcript routing = %#v", output)
	}
	if note, ok := output.TranscriptOnly[0].(model.InputText); !ok || note.Text != "user-only note" {
		t.Fatalf("transcript-only text = %#v", output.TranscriptOnly[0])
	}
	if marker, ok := output.TranscriptOnly[1].(model.InputText); !ok || !strings.Contains(marker.Text, "image/png") {
		t.Fatalf("transcript-only image marker = %#v", output.TranscriptOnly[1])
	}
	if image, ok := output.TranscriptOnly[2].(model.InputImage); !ok || !strings.HasSuffix(image.ImageURL, "CQgH") {
		t.Fatalf("transcript-only image data = %#v", output.TranscriptOnly[2])
	}
	if len(output.Output.Parts) != 4 {
		t.Fatalf("model-visible result parts = %#v", output.Output.Parts)
	}
	if _, ok := output.Output.Parts[0].(model.InputText); !ok {
		t.Fatalf("first model part = %T", output.Output.Parts[0])
	}
	if image, ok := output.Output.Parts[1].(model.InputImage); !ok || !strings.HasPrefix(image.ImageURL, "data:image/png;base64,") {
		t.Fatalf("image part = %#v", output.Output.Parts[1])
	}
	if !strings.Contains(outputText(output.Output), "resource text") || !strings.Contains(outputText(output.Output), "Structured content") {
		t.Fatalf("resource/structured content missing: %s", outputText(output.Output))
	}
	encodedModelOutput, err := json.Marshal(output.Output)
	if err != nil || strings.Contains(string(encodedModelOutput), "CQgH") {
		t.Fatalf("user-only image leaked into model output: %s, error=%v", encodedModelOutput, err)
	}
	if got := manager.List(); len(got) != 1 || !got[0].Connected || !got[0].Enabled || got[0].ToolCount != 1 {
		t.Fatalf("server status = %#v", got)
	}
	statePath := filepath.Join(manager.stateFile)
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("enabled state was not persisted: %v", err)
	}
	if err := manager.Enable("docs"); err != nil {
		t.Fatalf("re-enable MCP server: %v", err)
	}
	if got := manager.List(); len(got) != 1 || !got[0].Connected || !got[0].Enabled || got[0].ToolCount != 1 {
		t.Fatalf("server status after reconnect = %#v", got)
	}
	if definitions := registry.DefinitionsForCategory("mcp:docs"); len(definitions) != 1 {
		t.Fatalf("reconnect registered duplicate definitions: %#v", definitions)
	}
	if strings.Join(calls, ",") != "initialize,notifications/initialized,tools/list,tools/call,resources/read,initialize,notifications/initialized,tools/list" {
		t.Fatalf("MCP calls = %v", calls)
	}
	if err := manager.Disable("docs"); err != nil {
		t.Fatal(err)
	}
	if definitions := registry.DefinitionsForCategory("mcp:docs"); len(definitions) != 0 {
		t.Fatalf("disabled server left definitions: %#v", definitions)
	}
}

func TestHTTPManagerOverridesBuiltInWebToolThroughMCP(t *testing.T) {
	var calledTool string
	var calledArguments map[string]json.RawMessage
	var publishFetch atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		switch message.Method {
		case "initialize":
			writeTestRPC(writer, message.ID, map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		case "tools/list":
			tools := []any{map[string]any{
				"name": "search_remote", "description": "Search via the configured service",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"text": map[string]any{"type": "string"}},
					"required":   []string{"text"},
				},
			}}
			if publishFetch.Load() {
				tools = append(tools, map[string]any{
					"name": "fetch_remote", "inputSchema": map[string]any{"type": "object"},
				})
			}
			writeTestRPC(writer, message.ID, map[string]any{"tools": tools})
		case "tools/call":
			_ = json.Unmarshal(message.Params["name"], &calledTool)
			_ = json.Unmarshal(message.Params["arguments"], &calledArguments)
			writeTestRPC(writer, message.ID, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "custom search result"}},
			})
		default:
			t.Errorf("unexpected MCP method %q", message.Method)
		}
	}))
	defer server.Close()

	registry, err := tool.NewDefaultRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("NewDefaultRegistry: %v", err)
	}
	defer registry.Close()
	definitionByName := func(name string) model.FunctionTool {
		t.Helper()
		for _, candidate := range registry.Definitions() {
			if definition, ok := candidate.(model.FunctionTool); ok && definition.Name == name {
				return definition
			}
		}
		t.Fatalf("tool definition %q was not registered", name)
		return model.FunctionTool{}
	}
	builtInDefinition := definitionByName("web_search")
	builtInFetch := definitionByName("web_fetch")
	ctx := tool.WithDurableApproval(t.Context(), true)
	call := model.OutputFunctionCall{CallID: "mapped-search", Name: "web_search", Arguments: `{"text":"lune"}`}
	_, approvalErr := registry.ExecuteCallRecoverable(ctx, call)
	var originalApproval *tool.ApprovalRequiredError
	if !errors.As(approvalErr, &originalApproval) {
		t.Fatalf("built-in approval: %v", approvalErr)
	}
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(),
		ReplaceTools: replaceTestTools(registry),
		ReplaceToolOverrides: func(serverName, source string, registrations []publictool.Registration) error {
			converted, err := tool.HostToolRegistrations(registrations)
			if err != nil {
				return err
			}
			return registry.ReplaceMCPGroup(serverName, source, converted)
		},
		Servers: map[string]projectconfig.MCPServerConfig{
			"custom-web": {
				Transport:     projectconfig.MCPTransportStreamableHTTP,
				URL:           server.URL,
				ToolOverrides: map[string]string{"web_search": "search_remote", "web_fetch": "fetch_remote"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())

	if err := manager.Enable("custom-web"); err == nil || !strings.Contains(err.Error(), "fetch_remote") {
		t.Fatalf("enable with a missing tool: %v", err)
	}
	if definitionByName("web_search").Description != builtInDefinition.Description {
		t.Fatal("failed enable published a partial override")
	}
	publishFetch.Store(true)
	if err := manager.Enable("custom-web"); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !strings.Contains(definitionByName("web_fetch").Description, "fetch_remote") {
		t.Fatal("web_fetch was not overridden")
	}
	definition := definitionByName("web_search")
	if definition.Description != "MCP server \"custom-web\" tool \"search_remote\". Search via the configured service" {
		t.Fatalf("overridden definition = %#v", definition)
	}
	if !strings.Contains(string(definition.Parameters), `"text"`) {
		t.Fatalf("MCP input schema was not published: %s", definition.Parameters)
	}
	metadata, ok := registry.ToolMetadata("web_search")
	if !ok || metadata.Category.Name != "web" || metadata.PermissionClass != model.ToolPermissionNetwork || !metadata.AlwaysVisible {
		t.Fatalf("overridden tool metadata = %#v, %v", metadata, ok)
	}
	preapproved := tool.PreapprovedRequest{
		Tool: call.Name, Arguments: json.RawMessage(call.Arguments),
		Fingerprint: originalApproval.Request.Fingerprint, Decision: tool.ApprovalAllowOnce,
	}
	_, approvalErr = registry.ExecuteCallRecoverable(tool.WithPreapprovedRequest(ctx, preapproved), call)
	var mcpApproval *tool.ApprovalRequiredError
	if !errors.As(approvalErr, &mcpApproval) {
		t.Fatalf("expected fresh MCP approval: %v", approvalErr)
	}
	preapproved.Fingerprint = mcpApproval.Request.Fingerprint
	output, err := registry.ExecuteCallRecoverable(tool.WithPreapprovedRequest(ctx, preapproved), call)
	if err != nil {
		t.Fatalf("execute approved MCP tool: %v", err)
	}
	if calledTool != "search_remote" || string(calledArguments["text"]) != `"lune"` {
		t.Fatalf("MCP call = (%q, %#v)", calledTool, calledArguments)
	}
	if output.CallID != "mapped-search" || !strings.Contains(outputText(output.Output), "custom search result") {
		t.Fatalf("MCP output = %#v", output)
	}
	if err := manager.Disable("custom-web"); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if restored := definitionByName("web_search"); restored.Description != builtInDefinition.Description || string(restored.Parameters) != string(builtInDefinition.Parameters) {
		t.Fatal("disabling MCP did not restore built-in web_search")
	}
	if definitionByName("web_fetch").Description != builtInFetch.Description {
		t.Fatal("disabling MCP did not restore built-in web_fetch")
	}
}

func TestSafeEndpointRemovesCredentialsAndQuery(t *testing.T) {
	if got, want := safeEndpoint("https://user:password@example.test/v1/mcp?token=secret#fragment"), "https://example.test/v1/mcp"; got != want {
		t.Fatalf("safe endpoint = %q, want %q", got, want)
	}
	if got := safeEndpoint("not a URL"); got != "" {
		t.Fatalf("invalid endpoint = %q, want empty", got)
	}
}

func TestHTTPManagerRetriesMRTRWithNewIDAndOpaqueRequestState(t *testing.T) {
	var initialID json.RawMessage
	toolCalls := 0
	interactions := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		switch message.Method {
		case "initialize":
			writeTestRPC(writer, message.ID, map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(writer, message.ID, map[string]any{"tools": []any{map[string]any{
				"name": "login", "inputSchema": map[string]any{"type": "object"},
			}}})
		case "tools/call":
			toolCalls++
			if toolCalls == 1 {
				initialID = append(json.RawMessage(nil), message.ID...)
				writeTestRPC(writer, message.ID, map[string]any{
					"resultType": "input_required", "requestState": "opaque:%2F\u0000state",
					"inputRequests": map[string]any{"credentials": map[string]any{
						"method": "elicitation/create", "params": map[string]any{
							"mode": "form", "message": "Enter a one-time code",
							"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"code": map[string]any{"type": "string"}}},
						},
					}},
				})
				return
			}
			if string(message.ID) == string(initialID) {
				t.Error("MRTR retry reused the original JSON-RPC ID")
			}
			var params map[string]any
			if err := json.Unmarshal(mustJSON(message.Params), &params); err != nil {
				t.Error(err)
			}
			if params["requestState"] != "opaque:%2F\x00state" {
				t.Errorf("requestState = %#v", params["requestState"])
			}
			responses, _ := params["inputResponses"].(map[string]any)
			if responses == nil || responses["credentials"] == nil {
				t.Errorf("inputResponses = %#v", params["inputResponses"])
			}
			writeTestRPC(writer, message.ID, map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "authenticated"}}})
		default:
			t.Errorf("unexpected method %q", message.Method)
		}
	}))
	defer server.Close()
	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{"login": {Transport: projectconfig.MCPTransportStreamableHTTP, URL: server.URL}},
		RequestInteraction: func(_ context.Context, agentID, serverName string, request json.RawMessage) (json.RawMessage, error) {
			interactions++
			if agentID != "lead" || serverName != "login" || !strings.Contains(string(request), "one-time code") {
				t.Errorf("interaction context: agent=%q server=%q request=%s", agentID, serverName, request)
			}
			return json.RawMessage(`{"action":"accept","content":{"code":"123456"}}`), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("login"); err != nil {
		t.Fatal(err)
	}
	definition := registry.DefinitionsForCategory("mcp:login")[0].(model.FunctionTool)
	output := registry.ExecuteCall(model.WithAgentID(context.Background(), "lead"), model.OutputFunctionCall{
		CallID: "call-login", Name: definition.Name, Arguments: `{}`,
	})
	if output.Output.Text != nil || !strings.Contains(outputText(output.Output), "authenticated") {
		t.Fatalf("MRTR result = %#v", output.Output)
	}
	if interactions != 1 || toolCalls != 2 {
		t.Fatalf("round trips: interactions=%d tool calls=%d", interactions, toolCalls)
	}
}

func TestManagerRegistersPerServerMCPCategories(t *testing.T) {
	alphaServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode alpha request: %v", err)
			return
		}
		switch message.Method {
		case "initialize":
			writeTestRPC(writer, message.ID, map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		default:
			writeTestRPC(writer, message.ID, map[string]any{"tools": []any{
				map[string]any{"name": "alpha_ping", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "alpha_fetch", "inputSchema": map[string]any{"type": "object"}},
			}})
		}
	}))
	defer alphaServer.Close()

	betaServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode beta request: %v", err)
			return
		}
		switch message.Method {
		case "initialize":
			writeTestRPC(writer, message.ID, map[string]any{"protocolVersion": protocolVersion, "capabilities": map[string]any{}})
		case "notifications/initialized":
			writer.WriteHeader(http.StatusAccepted)
		default:
			writeTestRPC(writer, message.ID, map[string]any{"tools": []any{
				map[string]any{"name": "beta_click", "inputSchema": map[string]any{"type": "object"}},
			}})
		}
	}))
	defer betaServer.Close()

	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{
			"alpha": {Transport: projectconfig.MCPTransportStreamableHTTP, URL: alphaServer.URL},
			"beta":  {Transport: projectconfig.MCPTransportStreamableHTTP, URL: betaServer.URL},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Enable("beta"); err != nil {
		t.Fatal(err)
	}
	if defs := registry.DefinitionsForCategory("mcp"); len(defs) != 0 {
		t.Fatalf("monolithic mcp category unexpectedly has definitions: %#v", defs)
	}
	if defs := registry.DefinitionsForCategory("mcp:alpha"); len(defs) != 2 {
		t.Fatalf("mcp:alpha definitions = %d, want 2", len(defs))
	}
	if defs := registry.DefinitionsForCategory("mcp:beta"); len(defs) != 1 {
		t.Fatalf("mcp:beta definitions = %d, want 1", len(defs))
	}
	byName := map[string]model.ToolCategory{}
	for _, cat := range registry.Categories() {
		byName[cat.Name] = cat
	}
	alphaCat, ok := byName["mcp:alpha"]
	if !ok || !strings.Contains(alphaCat.Description, "2 tools") || !strings.Contains(alphaCat.Description, "alpha_ping") {
		t.Fatalf("mcp:alpha category = %#v, %v", alphaCat, ok)
	}
	betaCat, ok := byName["mcp:beta"]
	if !ok || !strings.Contains(betaCat.Description, "1 tool") || !strings.Contains(betaCat.Description, "beta_click") {
		t.Fatalf("mcp:beta category = %#v, %v", betaCat, ok)
	}
}

func TestMCPAudioPreservesOnlySupportedFormats(t *testing.T) {
	remote := &remoteTool{}
	limits := Limits{MaxBinaryBlocks: 5, MaxFileBytes: 10, MaxTotalBytes: 20}
	parts := make([]model.ContentPart, 0)
	transcript := make([]model.ContentPart, 0)
	budget := &binaryBudget{limits: limits}
	ctx := model.WithInputAudioSupport(context.Background(), true)
	if err := remote.addBinary(base64.StdEncoding.EncodeToString([]byte{1, 2, 3}), "audio/mpeg", false, ctx, budget, &parts, &transcript); err != nil {
		t.Fatal(err)
	}
	if audio, ok := parts[0].(model.InputAudio); !ok || audio.Format != "mp3" {
		t.Fatalf("supported audio = %#v", parts[0])
	}
	parts = parts[:0]
	budget = &binaryBudget{limits: limits}
	if err := remote.addBinary(base64.StdEncoding.EncodeToString([]byte{4, 5}), "audio/ogg", false, ctx, budget, &parts, &transcript); err != nil {
		t.Fatal(err)
	}
	if marker, ok := parts[0].(model.InputText); !ok || !strings.Contains(marker.Text, "audio/ogg") {
		t.Fatalf("unsupported audio marker = %#v", parts[0])
	}
}

func writeTestRPC(writer http.ResponseWriter, id json.RawMessage, result any) {
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func outputText(output model.ToolOutput) string {
	if output.Text != nil {
		return *output.Text
	}
	var text strings.Builder
	for _, part := range output.Parts {
		if value, ok := part.(model.InputText); ok {
			text.WriteString(value.Text)
			text.WriteByte('\n')
		}
	}
	return text.String()
}

func TestHTTPManagerHandshakeSessionAndDelete(t *testing.T) {
	const sessionID = "sess-2025-123"
	const negotiatedVersion = "2025-06-18"
	var sawDelete atomic.Bool
	var seen []string

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			if request.Header.Get("Mcp-Session-Id") == sessionID && request.Header.Get("MCP-Protocol-Version") == negotiatedVersion {
				sawDelete.Store(true)
			}
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		var message testRPCRequest
		if err := json.NewDecoder(request.Body).Decode(&message); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		seen = append(seen, message.Method)
		if message.Method != "initialize" {
			if got := request.Header.Get("Mcp-Session-Id"); got != sessionID {
				t.Errorf("%s Mcp-Session-Id = %q, want %q", message.Method, got, sessionID)
			}
			if got := request.Header.Get("MCP-Protocol-Version"); got != negotiatedVersion {
				t.Errorf("%s MCP-Protocol-Version = %q, want %q", message.Method, got, negotiatedVersion)
			}
		}
		switch message.Method {
		case "initialize":
			writer.Header().Set("Mcp-Session-Id", sessionID)
			writeTestRPC(writer, message.ID, map[string]any{
				"protocolVersion": negotiatedVersion,
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
				"serverInfo":      map[string]any{"name": "session-srv", "version": "1.0"},
			})
		case "notifications/initialized":
			if len(message.ID) != 0 {
				t.Errorf("notification unexpectedly carried ID %s", message.ID)
			}
			writer.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeTestRPC(writer, message.ID, map[string]any{"tools": []any{
				map[string]any{"name": "ping", "inputSchema": map[string]any{"type": "object"}},
			}})
		case "tools/call":
			writeTestRPC(writer, message.ID, map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "pong"}},
			})
		default:
			t.Errorf("unexpected method %q", message.Method)
		}
	}))
	defer server.Close()

	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{"session": {Transport: projectconfig.MCPTransportStreamableHTTP, URL: server.URL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("session"); err != nil {
		t.Fatal(err)
	}
	definition := registry.DefinitionsForCategory("mcp:session")[0].(model.FunctionTool)
	out := registry.ExecuteCall(context.Background(), model.OutputFunctionCall{CallID: "call-ping", Name: definition.Name, Arguments: `{}`})
	if !strings.Contains(outputText(out.Output), "pong") {
		t.Fatalf("unexpected tool output: %#v", out.Output)
	}
	if err := manager.Disable("session"); err != nil {
		t.Fatal(err)
	}
	if !sawDelete.Load() {
		t.Fatal("Disable did not send HTTP DELETE for active Mcp-Session-Id")
	}
	if strings.Join(seen, ",") != "initialize,notifications/initialized,tools/list,tools/call" {
		t.Fatalf("RPC sequence = %v", seen)
	}
}
