package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestMCPStdioHelper(t *testing.T) {
	if os.Getenv("LUNE_MCP_STDIO_HELPER") != "1" {
		return
	}
	mode := os.Getenv("LUNE_MCP_STDIO_MODE")
	if mode == "hold_stdout" {
		time.Sleep(2 * time.Second)
		return
	}
	if mode == "inherited" {
		child := exec.Command(os.Args[0], "-test.run=^TestMCPStdioHelper$")
		child.Env = mergeEnvironment(os.Environ(), map[string]string{"LUNE_MCP_STDIO_MODE": "hold_stdout"})
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		return
	}
	if mode == "fail_with_stderr" {
		_, _ = os.Stderr.WriteString("fatal config error: missing API token\n")
		os.Exit(1)
	}
	if path := os.Getenv("LUNE_MCP_STDIO_STARTS"); path != "" {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.WriteString("start\n")
		_ = file.Close()
	}
	if mode == "stubborn" {
		time.Sleep(30 * time.Second)
		return
	}
	var deferred []byte
	var listCount int
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  map[string]any  `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		if len(request.ID) == 0 || strings.HasPrefix(request.Method, "notifications/") {
			continue
		}
		if request.Method == "test/no_response" {
			return
		}
		result := map[string]any{
			"method":     request.Method,
			"token":      request.Params["token"],
			"parent":     os.Getenv("LUNE_MCP_STDIO_PARENT"),
			"override":   os.Getenv("LUNE_MCP_STDIO_OVERRIDE"),
			"unselected": os.Getenv("LUNE_MCP_STDIO_UNSELECTED"),
		}
		if request.Method == "initialize" {
			result["protocolVersion"] = protocolVersion
			result["capabilities"] = map[string]any{"tools": map[string]any{"listChanged": true}}
			result["serverInfo"] = map[string]any{"name": "helper", "version": "1.0"}
		}
		marker := os.Getenv("LUNE_MCP_STDIO_EXIT_MARKER")
		exitAfterResponse := false
		emitToolsChanged := false
		if request.Method == "tools/list" {
			listCount++
			result["tools"] = []any{map[string]any{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}
			if mode == "dynamic_tools" {
				if listCount == 1 {
					result["tools"] = []any{map[string]any{"name": "first", "inputSchema": map[string]any{"type": "object"}}}
					emitToolsChanged = true
				} else {
					result["tools"] = []any{
						map[string]any{"name": "first", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "second", "inputSchema": map[string]any{"type": "object"}},
					}
				}
			}
			if mode == "overrides" {
				var tools []any
				for _, name := range []string{"read", "start", "status", "stop"} {
					tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object"}})
				}
				result["tools"] = tools
			}
			if marker != "" {
				if data, err := os.ReadFile(marker); err == nil && string(data) == "initial" {
					_ = os.WriteFile(marker, []byte("exited"), 0600)
					exitAfterResponse = true
				}
			}
		}
		if request.Method == "prompts/list" {
			result["prompts"] = []any{}
		}
		if request.Method == "tools/call" {
			if path := os.Getenv("LUNE_MCP_STDIO_CALLS"); path != "" {
				file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = file.WriteString("call\n")
				_ = file.Close()
			}
			result["resultType"] = "complete"
			result["content"] = []any{map[string]any{"type": "text", "text": "call completed"}}
			if mode == "overrides" {
				name, _ := request.Params["name"].(string)
				result["content"] = []any{map[string]any{"type": "text", "text": "called " + name}}
				if name == "start" {
					result["structuredContent"] = map[string]any{"command_id": "test-command"}
				}
			}
		}
		response, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		if request.Method == "test/error" {
			response, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -1, "message": "expected error"}})
		}
		delayPromptList := request.Method == "prompts/list" && os.Getenv("LUNE_MCP_STDIO_PROMPT_DELAY") == "1"
		if request.Method == "test/delay" || request.Method == "test/reverse" && deferred == nil || delayPromptList {
			deferred = response
			if path := os.Getenv("LUNE_MCP_STDIO_SEEN"); path != "" {
				_ = os.WriteFile(path, []byte("seen"), 0600)
			}
			continue
		}
		if request.Method == "test/release" && deferred != nil {
			_, _ = os.Stdout.Write(append(deferred, '\n'))
			deferred = nil
		}
		_, _ = os.Stdout.Write(append(response, '\n'))
		if emitToolsChanged {
			notice, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
			_, _ = os.Stdout.Write(append(notice, '\n'))
		}
		if request.Method == "test/close_input" {
			_ = os.Stdin.Close()
			if path := os.Getenv("LUNE_MCP_STDIO_SEEN"); path != "" {
				_ = os.WriteFile(path, []byte("seen"), 0600)
			}
			time.Sleep(30 * time.Second)
			return
		}
		if request.Method == "test/reverse" && deferred != nil {
			_, _ = os.Stdout.Write(append(deferred, '\n'))
			deferred = nil
		}
		if exitAfterResponse || request.Method == "test/final_exit" {
			return
		}
	}
}

func TestStdioOverridesFileAndCommandTools(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "file.txt"), []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := tool.NewDefaultRegistry(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetCommandManager(nil); err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(Options{
		Workspace: workspace, StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		ReplaceToolOverrides: func(name, source string, registrations []publictool.Registration) error {
			converted, err := tool.MCPToolRegistrations(registrations)
			if err != nil {
				return err
			}
			return registry.ReplaceMCPGroup(name, source, converted)
		},
		Servers: map[string]projectconfig.MCPServerConfig{"local": {
			Transport: projectconfig.MCPTransportStdio, Command: os.Args[0],
			Args: []string{"-test.run=^TestMCPStdioHelper$"},
			Env:  map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_MODE": "overrides"},
			ToolOverrides: map[string]string{
				"read_file": "read", "command": "start", "command_status": "status", "command_stop": "stop",
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("local"); err != nil {
		t.Fatal(err)
	}
	owner := publictool.WithCallIdentity(t.Context(), publictool.CallIdentity{SessionID: "owner", ExecutionID: "run", AgentID: "lead"})
	other := publictool.WithCallIdentity(t.Context(), publictool.CallIdentity{SessionID: "other", ExecutionID: "run", AgentID: "lead"})
	for _, call := range []struct{ name, args, expected string }{
		{"read_file", `{"path":"file.txt"}`, "called read"},
		{"command", `{"command":"true"}`, "called start"},
		{"command_status", `{"command_id":"test-command"}`, "called status"},
		{"command_stop", `{"command_id":"test-command"}`, "called stop"},
	} {
		result := registry.Run(owner, call.name, json.RawMessage(call.args))
		if result.Err != nil || result.ModelOutput == nil || !strings.Contains(outputText(*result.ModelOutput), call.expected) {
			t.Fatalf("%s returned %#v", call.name, result)
		}
	}
	if got := registry.Run(other, "command_stop", json.RawMessage(`{"command_id":"test-command"}`)); got.Err == nil {
		t.Fatal("allowed an MCP command stop from another session")
	}
	if got := registry.Run(owner, "read_file", json.RawMessage(`{"path":"../outside"}`)); got.Err == nil {
		t.Fatal("forwarded a file path that escapes the workspace")
	}
	if err := manager.Disable("local"); err != nil {
		t.Fatal(err)
	}
	result := registry.Run(owner, "read_file", json.RawMessage(`{"path":"file.txt"}`))
	if result.Err != nil || !strings.Contains(result.Output, "contents") {
		t.Fatalf("restored read_file returned %#v", result)
	}
}

func TestManagerRestartsExitedStdioForFutureCallsOnly(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	marker := workspace + string(os.PathSeparator) + "stdio-process-state"
	if err := os.WriteFile(marker, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetPermissionMode(tool.PermissionModeFullAccess); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(Options{
		Workspace: workspace, StateDir: stateDir, ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{"local": {
			Transport: projectconfig.MCPTransportStdio, Command: os.Args[0],
			Args: []string{"-test.run=^TestMCPStdioHelper$"},
			Env:  map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_EXIT_MARKER": marker},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("local"); err != nil {
		t.Fatal(err)
	}
	definitions := registry.DefinitionsForCategory("mcp:local")
	if len(definitions) != 1 {
		t.Fatalf("initial tools = %#v", definitions)
	}
	manager.mu.Lock()
	original := manager.instances["local"].client.(*stdioTransport)
	manager.mu.Unlock()
	if !waitUntil(original.closed, time.Now().Add(5*time.Second)) || !waitUntil(original.processDone, time.Now().Add(5*time.Second)) {
		t.Fatal("original MCP process did not exit")
	}
	first := definitions[0].(model.FunctionTool)
	firstResult := registry.ExecuteCall(context.Background(), model.OutputFunctionCall{CallID: "first", Name: first.Name, Arguments: `{}`})
	if firstResult.Output.Text == nil || !strings.Contains(*firstResult.Output.Text, "restarted") {
		t.Fatalf("call after process exit = %#v", firstResult.Output)
	}
	if status := manager.List()[0]; !status.Connected {
		t.Fatalf("server not restarted for a later call: %#v", status)
	}
	definitions = registry.DefinitionsForCategory("mcp:local")
	second := definitions[0].(model.FunctionTool)
	secondResult := registry.ExecuteCall(context.Background(), model.OutputFunctionCall{CallID: "second", Name: second.Name, Arguments: `{}`})
	if secondResult.Output.Text != nil || !strings.Contains(outputText(secondResult.Output), "call completed") {
		t.Fatalf("future call output = %#v", secondResult.Output)
	}
}

func TestStdioTransportUsesJSONLinesAndMergedEnvironment(t *testing.T) {
	t.Setenv("LUNE_MCP_STDIO_PARENT", "parent")
	t.Setenv("LUNE_MCP_STDIO_UNSELECTED", "must-not-leak")
	transport, err := startStdio(projectconfig.MCPServerConfig{
		Transport:  projectconfig.MCPTransportStdio,
		Command:    os.Args[0],
		Args:       []string{"-test.run=^TestMCPStdioHelper$"},
		InheritEnv: []string{"LUNE_MCP_STDIO_PARENT"},
		Env:        map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_OVERRIDE": "config"},
	}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	result, err := transport.Request(context.Background(), "tools/list", map[string]any{}, "", nil)
	if err != nil {
		t.Fatalf("stdio request: %v", err)
	}
	var response struct {
		Method     string `json:"method"`
		Parent     string `json:"parent"`
		Override   string `json:"override"`
		Unselected string `json:"unselected"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		t.Fatal(err)
	}
	if response.Method != "tools/list" || response.Parent != "parent" || response.Override != "config" {
		t.Fatalf("stdio response = %#v", response)
	}
	if response.Unselected != "" {
		t.Fatalf("unselected inherited environment value leaked to MCP process: %q", response.Unselected)
	}
	if err := transport.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEncodeHeaderValueProtectsUnsafeValues(t *testing.T) {
	if got := encodeHeaderValue("plain"); got != "plain" {
		t.Fatalf("plain header = %q", got)
	}
	if got := encodeHeaderValue("line\nfeed"); !strings.HasPrefix(got, "=?base64?") || !strings.HasSuffix(got, "?=") {
		t.Fatalf("unsafe header value = %q", got)
	}
	if got := encodeHeaderValue("=?base64?literal?="); got == "=?base64?literal?=" {
		t.Fatal("sentinel-looking literal was not encoded")
	}
}

func TestStdioDynamicToolsListChangedRefreshesRegistry(t *testing.T) {
	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{"dyn": {
			Transport: projectconfig.MCPTransportStdio, Command: os.Args[0],
			Args: []string{"-test.run=^TestMCPStdioHelper$"},
			Env:  map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_MODE": "dynamic_tools"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	if err := manager.Enable("dyn"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if defs := registry.DefinitionsForCategory("mcp:dyn"); len(defs) == 2 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("tools did not refresh on notifications/tools/list_changed: %#v", registry.DefinitionsForCategory("mcp:dyn"))
}

func TestStdioStartupFailureIncludesStderr(t *testing.T) {
	registry := testRegistry(t)
	manager, err := NewManager(Options{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ReplaceTools: replaceTestTools(registry),
		Servers: map[string]projectconfig.MCPServerConfig{"broken": {
			Transport: projectconfig.MCPTransportStdio, Command: os.Args[0],
			Args: []string{"-test.run=^TestMCPStdioHelper$"},
			Env:  map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_MODE": "fail_with_stderr"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close(context.Background())
	err = manager.Enable("broken")
	if err == nil {
		t.Fatal("expected broken stdio server Enable to fail")
	}
	if !strings.Contains(err.Error(), "missing API token") {
		t.Fatalf("error = %v, want stderr snippet 'missing API token'", err)
	}
}
