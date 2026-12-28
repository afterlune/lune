package bootstrap

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/internal/host"
	audit "github.com/afterlune/lune/app/internal/host/examples/permissions"
	"github.com/afterlune/lune/app/internal/host/model"
)

func TestCommandEnvironmentRefreshesBetweenTurns(t *testing.T) {
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("one"), completedText("two"), completedText("three")}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), provider, nil)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := rt.Close(ctx); err != nil {
			t.Errorf("closing runtime: %v", err)
		}
	}()
	session := mustCreatePlanSession(t, rt)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	name := "rg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for i := range 3 {
		if i == 2 {
			if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
				t.Fatal(err)
			}
		}
		input, err := core.NewTaskInput("inspect")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.RunTask(t.Context(), core.TaskRequest{SessionID: session, Input: input}); err != nil {
			t.Fatal(err)
		}
	}
	requests := provider.snapshotRequests()
	if len(requests) != 3 {
		t.Fatalf("got %d requests", len(requests))
	}
	for i, req := range requests {
		text := modelRequestText(req)
		index := strings.LastIndex(text, "[Runtime context]")
		if index < 0 || strings.Contains(text, bin) || (i < 2 && strings.Count(text, "No PATH match: ") != 1) {
			t.Fatalf("turn %d leaked PATH or duplicated the snapshot", i)
		}
		latest := text[index:]
		if !strings.Contains(latest, "Initial working directory: workspace root") || !strings.Contains(latest, "Each invocation starts a new shell.") {
			t.Fatalf("turn %d missing command startup facts", i)
		}
		if i < 2 {
			if !strings.Contains(latest, name) || strings.Contains(latest, "PATH matches") {
				t.Fatal("unexpected command match")
			}
		} else if !strings.Contains(latest, "PATH matches: "+name) || strings.Count(text, "Host platform: ") != 2 {
			t.Fatal("new PATH match did not append one snapshot")
		}
	}
}

func TestBootstrapUsesPermissionProviderDefault(t *testing.T) {
	project, providers := testProjectWithProvider()
	cfg := core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: providers}
	bare, err := core.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer bare.Close(context.Background())
	if got := bare.PermissionMode(); got != core.PermissionReadOnly {
		t.Fatalf("bare default %q", got)
	}
	cfg.PermissionProvider = audit.Provider{}
	rt, err := New(Config{Config: cfg, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	if got := rt.PermissionMode(); got != "audit" || rt.SetPermissionMode(core.PermissionWorkspace) == nil {
		t.Fatalf("custom mode %q", got)
	}
}

func TestEnvironmentMCPHelper(t *testing.T) {
	if os.Getenv("LUNE_TEST_ENVIRONMENT_MCP") != "1" {
		return
	}
	// Simulate loss of the transport while this process is idle.
	if marker := os.Getenv("LUNE_TEST_MCP_LINK"); marker != "" {
		go func() {
			for {
				data, err := os.ReadFile(marker)
				if err == nil && string(data) == "offline" {
					os.Exit(1)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params map[string]any
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result["protocolVersion"] = req.Params["protocolVersion"]
			result["capabilities"] = map[string]any{"tools": map[string]any{}}
			result["serverInfo"] = map[string]string{"name": "env", "version": "1"}
		case "tools/list":
			var tools []any
			for _, name := range []string{"start", "status", "stop"} {
				tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]string{"type": "object"}, "annotations": map[string]bool{"readOnlyHint": name == "status"}})
			}
			result["tools"] = tools
		}
		if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			return
		}
	}
}

func TestEnvironmentFollowsActiveCommandOwner(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "link")
	project, providers := testProjectWithProvider()
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("one"), completedText("two"), completedText("three"), completedText("four")}}
	providers["stub"] = provider
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: providers},
		Memory: mcp.MemoryConfig{Disabled: true}, MCPServers: map[string]mcp.ServerConfig{"remote": {
			Transport: mcp.TransportStdio, Command: os.Args[0], Args: []string{"-test.run=^TestEnvironmentMCPHelper$"},
			Env:           map[string]string{"LUNE_TEST_ENVIRONMENT_MCP": "1", "LUNE_TEST_MCP_LINK": marker},
			ToolOverrides: map[string]string{"command": "start", "command_status": "status", "command_stop": "stop"},
		}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := rt.Close(ctx); err != nil {
			t.Errorf("closing runtime: %v", err)
		}
	}()
	session := mustCreatePlanSession(t, rt)
	switchLink := func(link, implementation string) {
		t.Helper()
		if err := os.WriteFile(marker, []byte(link), 0600); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			list := rt.MCPServers()
			if len(list) == 1 && list[0].OverrideImplementation == implementation && list[0].Retrying == (link == "offline") {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("MCP did not switch to %s", implementation)
	}
	for i, local := range []bool{true, false, true, false} {
		switch i {
		case 1:
			if err := rt.EnableMCPServer("remote"); err != nil {
				t.Fatal(err)
			}
		case 2:
			switchLink("offline", "builtin")
		case 3:
			switchLink("online", "mcp")
		}
		in, _ := core.NewTaskInput("inspect")
		if _, err := rt.RunTask(t.Context(), core.TaskRequest{SessionID: session, Input: in}); err != nil {
			t.Fatal(err)
		}
		req := provider.snapshotRequests()[i]
		var declared bool
		for _, d := range req.Tools {
			if fn, ok := d.(model.FunctionTool); ok && fn.Name == "command" {
				declared = true
			}
		}
		if !declared {
			t.Fatalf("turn %d lost command declaration", i)
		}
		text := modelRequestText(req)
		last := strings.LastIndex(text, "[Runtime context]")
		if last < 0 {
			t.Fatal("missing runtime context")
		}
		for _, fact := range []string{"Shell: ", "sandbox_permissions=network", "Initial working directory:"} {
			if strings.Contains(text[last:], fact) != local {
				t.Fatalf("turn %d local=%v incorrect fact %q", i, local, fact)
			}
		}
	}
}
