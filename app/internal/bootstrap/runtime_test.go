package bootstrap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/subagent"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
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

type subagentScriptedProvider struct {
	called bool
}

func (p *subagentScriptedProvider) Name() string { return "stub" }

func (p *subagentScriptedProvider) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if !p.called {
		for _, def := range req.Tools {
			if fn, ok := def.(model.FunctionTool); ok && fn.Name == subagent.ToolName {
				p.called = true
				return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
					model.OutputFunctionCall{
						CallID:    "subagent-1",
						Name:      subagent.ToolName,
						Arguments: `{"mode":"task","model":"main","task":"say hi"}`,
					},
				}}, nil
			}
		}
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "member-ok"}}},
	}}, nil
}

func (p *subagentScriptedProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp}); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func TestExtensionsSubagentAutoWiresAndReloads(t *testing.T) {
	ctx := context.Background()
	project, _ := testProjectWithProvider()
	rawSubagent, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	project.Extensions = map[string]json.RawMessage{subagent.ConfigKey: rawSubagent}
	provider := &subagentScriptedProvider{}

	rt, err := New(Config{
		Config: core.Config{
			Workspace:      t.TempDir(),
			StateDir:       t.TempDir(),
			ProjectConfig:  &project,
			ModelProviders: map[string]model.Provider{"stub": provider},
		},
	})
	if err != nil {
		t.Fatalf("New with extensions.subagent: %v", err)
	}
	defer rt.Close(ctx)
	if rt.SubagentConfig().MaxChildrenPerAgent == 0 {
		t.Fatal("expected extensions.subagent to wire the subagent tool automatically")
	}
	if got := rt.SubagentConfig(); got.MaxChildrenPerAgent != 2 || got.MaxDepth != 1 {
		t.Fatalf("SubagentConfig() = %+v", got)
	}
	if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("delegate")
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
	if err != nil || res.Status != core.TaskCompleted {
		t.Fatalf("RunTask = %+v err=%v", res, err)
	}
	if !provider.called {
		t.Fatal("subagent tool was not exposed to the model")
	}

	// Reload with updated subagent limits.
	rawUpdated, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 5, MaxDepth: 3})
	if err != nil {
		t.Fatal(err)
	}
	next := project
	next.Extensions = map[string]json.RawMessage{subagent.ConfigKey: rawUpdated}
	if _, err := rt.ReloadProjectConfig(ctx, next, ""); err != nil {
		t.Fatalf("ReloadProjectConfig update subagent: %v", err)
	}
	if got := rt.SubagentConfig(); got.MaxChildrenPerAgent != 5 || got.MaxDepth != 3 {
		t.Fatalf("SubagentConfig after reload = %+v", got)
	}

	// Reload without extensions.subagent disables the subagent tool.
	disabled := project
	disabled.Extensions = nil
	if _, err := rt.ReloadProjectConfig(ctx, disabled, ""); err != nil {
		t.Fatalf("ReloadProjectConfig disable subagent: %v", err)
	}
	if rt.SubagentConfig().MaxChildrenPerAgent != 0 {
		t.Fatal("expected the subagent tool to be cleared after removing extensions.subagent")
	}
}

type blockingReloadProvider struct {
	started chan struct{}
	release chan struct{}
}

func (p *blockingReloadProvider) Name() string { return "stub" }

func (p *blockingReloadProvider) CreateResponse(ctx context.Context, _ model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	select {
	case <-p.started:
	default:
		close(p.started)
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "done"}}},
	}}, nil
}

func (p *blockingReloadProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp}); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func TestReloadProjectConfigDefersSubagentUpdateWhileTaskRunning(t *testing.T) {
	ctx := context.Background()
	project, _ := testProjectWithProvider()
	rawSubagent, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	project.Extensions = map[string]json.RawMessage{subagent.ConfigKey: rawSubagent}
	provider := &blockingReloadProvider{started: make(chan struct{}), release: make(chan struct{})}

	rt, err := New(Config{
		Config: core.Config{
			Workspace:      t.TempDir(),
			StateDir:       t.TempDir(),
			ProjectConfig:  &project,
			ModelProviders: map[string]model.Provider{"stub": provider},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)

	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("hold")
	if err != nil {
		t.Fatal(err)
	}
	taskDone := make(chan error, 1)
	go func() {
		_, runErr := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
		taskDone <- runErr
	}()
	<-provider.started

	rawUpdated, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 6, MaxDepth: 3})
	if err != nil {
		t.Fatal(err)
	}
	next := project
	next.Extensions = map[string]json.RawMessage{subagent.ConfigKey: rawUpdated}
	originalRuntime := rt.ProjectRuntimeConfig()
	next.Runtime.ContextWindow = originalRuntime.ContextWindow + 8192
	res, err := rt.ReloadProjectConfig(ctx, next, "")
	if err != nil {
		close(provider.release)
		<-taskDone
		t.Fatalf("ReloadProjectConfig while running: %v", err)
	}
	if err == nil && (res.Reloaded || rt.ProjectRuntimeConfig() != originalRuntime) {
		close(provider.release)
		<-taskDone
		t.Fatal("published part of a pending configuration")
	}
	if !res.SubagentPending {
		close(provider.release)
		<-taskDone
		t.Fatalf("expected SubagentPending=true while task is running, got %+v", res)
	}
	if got := rt.SubagentConfig(); got.MaxChildrenPerAgent != 2 || got.MaxDepth != 1 {
		close(provider.release)
		<-taskDone
		t.Fatalf("SubagentConfig mutated while task running: %+v", got)
	}

	close(provider.release)
	if err := <-taskDone; err != nil {
		t.Fatalf("RunTask failed: %v", err)
	}
	res, err = rt.ReloadProjectConfig(ctx, next, "")
	if err != nil || res.SubagentPending {
		t.Fatalf("ReloadProjectConfig after idle = %+v, err=%v", res, err)
	}
	if got := rt.SubagentConfig(); got.MaxChildrenPerAgent != 6 || got.MaxDepth != 3 {
		t.Fatalf("SubagentConfig after idle reload = %+v, want {6 3}", got)
	}
}

func TestReloadProjectConfigPreservesExplicitSubagentOptions(t *testing.T) {
	ctx := context.Background()
	project, providers := testProjectWithProvider()
	rt, err := New(Config{
		Config: core.Config{
			Workspace:      t.TempDir(),
			StateDir:       t.TempDir(),
			ProjectConfig:  &project,
			ModelProviders: providers,
		},
		SubagentOptions: &subagent.Config{MaxChildrenPerAgent: 3, MaxDepth: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)

	if _, err := rt.ReloadProjectConfig(ctx, project, ""); err != nil {
		t.Fatalf("ReloadProjectConfig without extensions.subagent: %v", err)
	}
	if rt.SubagentConfig().MaxChildrenPerAgent == 0 {
		t.Fatal("explicit SubagentOptions runner was removed by reload")
	}
	if got := rt.SubagentConfig(); got.MaxChildrenPerAgent != 3 || got.MaxDepth != 4 {
		t.Fatalf("explicit SubagentOptions overwritten by reload: %+v, want {3 4}", got)
	}
}

type recordingCommandExecutor struct {
	mu   sync.Mutex
	seen []tool.CommandRequest
}

func (e *recordingCommandExecutor) Execute(_ context.Context, req tool.CommandRequest) (tool.CommandResult, error) {
	e.mu.Lock()
	e.seen = append(e.seen, req)
	e.mu.Unlock()
	exitCode := 0
	return tool.CommandResult{ExitCode: &exitCode, Output: "cmd-ok"}, nil
}

type queuedToolProvider struct {
	mu          sync.Mutex
	steps       []model.OutputFunctionCall
	toolOutputs []string
}

func (p *queuedToolProvider) Name() string { return "stub" }

func (p *queuedToolProvider) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Input != nil {
		for _, item := range req.Input.Items {
			if out, ok := item.(model.InputFunctionCallOutput); ok {
				text := ""
				if out.Output.Text != nil {
					text = *out.Output.Text
				}
				p.toolOutputs = append(p.toolOutputs, out.CallID+":"+text)
			}
		}
	}
	if len(p.steps) == 0 {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
			model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "done"}}},
		}}, nil
	}
	call := p.steps[0]
	p.steps = p.steps[1:]
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{call}}, nil
}

func (p *queuedToolProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err != nil {
		return nil, err
	}
	if emit != nil {
		if err := emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: resp}); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func TestRebindSessionReopensCodingToolsetAndClearsAuthorizations(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	ws := filepath.Join(parent, "repo")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "old.txt"), []byte("old-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	sessions := storageMemory.NewSessionStore()
	project, _ := testProjectWithProvider()
	provider := &queuedToolProvider{}
	cmdExec := &recordingCommandExecutor{}

	open := func() *Runtime {
		t.Helper()
		rt, err := New(Config{
			Config: core.Config{
				Workspace:       ws,
				StateDir:        stateDir,
				ProjectConfig:   &project,
				ModelProviders:  map[string]model.Provider{"stub": provider},
				SessionStore:    sessions,
				CommandExecutor: cmdExec,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
			_ = rt.Close(ctx)
			t.Fatal(err)
		}
		return rt
	}

	rt := open()
	defer func() { _ = rt.Close(ctx) }()

	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sess.WorkspaceIdentity == "" {
		t.Fatal("expected coding preset to populate session WorkspaceIdentity")
	}

	// Seed persisted approvals and path grants so RebindSession must actively clear them.
	snap, err := sessions.Get(ctx, sess.ID, rt.Workspace())
	if err != nil {
		t.Fatalf("sessions.Get: %v", err)
	}
	var seeded core.Session
	if err := json.Unmarshal(snap.Data, &seeded); err != nil {
		t.Fatalf("unmarshal session snapshot: %v", err)
	}
	seeded.Approvals = []tool.SessionApproval{{Tool: "command", Fingerprint: "fp-before-rebind"}}
	seeded.PathGrants = []tool.PathGrant{{Path: parent, Access: tool.PathRead}}
	seededData, err := json.Marshal(seeded)
	if err != nil {
		t.Fatalf("marshal seeded session: %v", err)
	}
	replaced, err := sessions.ReplaceDataIfUnchanged(ctx, sess.ID, rt.Workspace(), snap.Data, seededData)
	if err != nil || !replaced {
		t.Fatalf("seed session authorizations: replaced=%v err=%v", replaced, err)
	}

	// Replace the workspace directory at the exact same path (keep old dir alive so inode cannot be reused).
	oldMoved := filepath.Join(parent, "repo-old")
	// Windows pins the directory against renaming for the lifetime of
	// os.Root. Exercise rebind across restart there, and live rebind on Unix.
	if runtime.GOOS == "windows" {
		if err := rt.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(ws, oldMoved); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "new.txt"), []byte("recreated-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	newInfo, err := os.Stat(ws)
	if err != nil {
		t.Fatal(err)
	}
	newID, err := workspacefs.FilesystemIdentity(ws)
	if err != nil || newID == "" || newID == sess.WorkspaceIdentity {
		t.Fatalf("expected new workspace identity: old=%q new=%q err=%v", sess.WorkspaceIdentity, newID, err)
	}

	if runtime.GOOS == "windows" {
		rt = open()
	}
	if staleRuntime, err := rt.OpenSessionRuntime(ctx, sess.ID); err != nil {
		t.Fatalf("OpenSessionRuntime before rebind = %v, want inspection access", err)
	} else {
		_ = staleRuntime.Close(ctx)
	}

	rebound, err := rt.RebindSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("RebindSession: %v", err)
	}
	if rebound.WorkspaceIdentity != newID || rt.WorkspaceIdentity() != newID {
		t.Fatalf("identity after rebind mismatch: session=%q runtime=%q want=%q", rebound.WorkspaceIdentity, rt.WorkspaceIdentity(), newID)
	}
	if len(rebound.Approvals) != 0 || len(rebound.PathGrants) != 0 {
		t.Fatalf("expected cleared authorizations after rebind: approvals=%+v grants=%+v", rebound.Approvals, rebound.PathGrants)
	}

	// Run real write_file, read_file (new.txt), read_file (old.txt must be absent), and command.
	provider.mu.Lock()
	provider.steps = []model.OutputFunctionCall{
		{CallID: "w1", Name: "write_file", Arguments: `{"path":"written.txt","content":"after-rebind"}`},
		{CallID: "r1", Name: "read_file", Arguments: `{"path":"new.txt"}`},
		{CallID: "r2", Name: "read_file", Arguments: `{"path":"old.txt"}`},
		{CallID: "c1", Name: "command", Arguments: `{"command":"echo ok"}`},
	}
	provider.toolOutputs = nil
	provider.mu.Unlock()

	input, err := core.NewTaskInput("verify tools after rebind")
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
	if err != nil || res.Status != core.TaskCompleted {
		t.Fatalf("RunTask after rebind = %+v err=%v", res, err)
	}

	data, err := os.ReadFile(filepath.Join(ws, "written.txt"))
	if err != nil || string(data) != "after-rebind" {
		t.Fatalf("write_file did not write into recreated workspace: data=%q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(oldMoved, "written.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("write_file leaked into old workspace: err=%v", err)
	}

	var sawNew, sawOldMissing, sawCmd bool
	provider.mu.Lock()
	outputs := append([]string(nil), provider.toolOutputs...)
	provider.mu.Unlock()
	for _, entry := range outputs {
		if strings.HasPrefix(entry, "r1:") && strings.Contains(entry, "recreated-content") {
			sawNew = true
		}
		if strings.HasPrefix(entry, "r2:") && !strings.Contains(entry, "old-content") {
			sawOldMissing = true
		}
		if strings.HasPrefix(entry, "c1:") && strings.Contains(entry, "cmd-ok") {
			sawCmd = true
		}
	}
	if !sawNew || !sawOldMissing || !sawCmd {
		t.Fatalf("unexpected tool outputs after rebind: %v", outputs)
	}

	cmdExec.mu.Lock()
	seenCmds := append([]tool.CommandRequest(nil), cmdExec.seen...)
	cmdExec.mu.Unlock()
	if len(seenCmds) != 1 {
		t.Fatalf("expected 1 command execution, got %d", len(seenCmds))
	}
	cmdDirInfo, err := os.Stat(seenCmds[0].Workspace)
	if err != nil || !os.SameFile(newInfo, cmdDirInfo) {
		t.Fatalf("command workspace did not match recreated directory: ws=%q err=%v", seenCmds[0].Workspace, err)
	}
}

var _ = tool.Registration{}

func TestDefaultToolDeclarations(t *testing.T) {
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("done")}}
	rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), provider, storageMemory.NewSessionStore())
	defer rt.Close(t.Context())
	sess, err := rt.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("inspect the project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RunTask(t.Context(), core.TaskRequest{SessionID: sess.ID, Input: input}); err != nil {
		t.Fatal(err)
	}
	requests := provider.snapshotRequests()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	defs := requests[0].Tools
	var names []string
	for _, def := range defs {
		fn, ok := def.(model.FunctionTool)
		if !ok || fn.Strict == nil || !*fn.Strict {
			t.Fatalf("expected a strict function, got %v", def)
		}
		names = append(names, fn.Name)
	}
	want := []string{"ask_user", "command", "edit_file", "read_file", "web_fetch", "web_search", "write_file", "select_tool_category"}
	if !slices.Equal(names, want) {
		t.Fatalf("initial tools = %v, want %v", names, want)
	}
	data, err := json.Marshal(defs)
	if err != nil || len(data) > 5200 {
		t.Fatalf("initial tools: %d bytes, err=%v", len(data), err)
	}
}

func TestBuiltInToolDiscovery(t *testing.T) {
	ctx := context.Background()
	project, _ := testProjectWithProvider()
	raw, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 1})
	if err != nil {
		t.Fatal(err)
	}
	project.Extensions = map[string]json.RawMessage{subagent.ConfigKey: raw}
	selectCategory := func(name string) *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: name, Name: "select_tool_category", Arguments: `{"category":"` + name + `"}`}}}
	}
	provider := &planRuntimeProvider{responses: []*model.ModelResponse{selectCategory("command"), selectCategory("goal"), completedText("done")}}
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider}}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := core.NewTaskInput("discover tools")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input}); err != nil || res.Status != core.TaskCompleted {
		t.Fatalf("RunTask = %+v err=%v", res, err)
	}
	requests := provider.snapshotRequests()
	if len(requests) != 3 {
		t.Fatalf("got %d requests", len(requests))
	}
	// command_status is registered but hidden until the session has readable command output.
	if !slices.ContainsFunc(rt.Toolset.Registrations(), func(reg tool.Registration) bool {
		return reg.Tool.Definition().Name == "command_status"
	}) {
		t.Fatal("missing command_status registration")
	}
	want := []string{"ask_user", "command", "edit_file", "read_file", "select_tool_category", "subagent", "web_fetch", "web_search", "write_file"}
	for i, req := range requests {
		if i == 1 {
			want = append(want, "command_stop")
		}
		if i == 2 {
			want = append(want, "update_goal")
		}
		var got []string
		for _, def := range req.Tools {
			if fn, ok := def.(model.FunctionTool); ok {
				got = append(got, fn.Name)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("request %d tools %v, want %v", i, got, want)
		}
	}
}

type mediaTestProvider struct{ *planRuntimeProvider }

func (mediaTestProvider) ProtocolCapabilities() model.ProtocolCapabilities {
	return model.ProtocolCapabilities{InputAudio: true, InputVideo: true}
}

func TestReadFileMediaReachesProviderAndReplays(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const audio = "\xff\xfb\x90\x64" + "00000000000000000000"
	const video = "\x00\x00\x00\x10ftypisom0000moovmdat"
	for path, data := range map[string]string{"a": audio, "v": video} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project, _ := testProjectWithProvider()
	project.Models.Profiles["main"] = model.ModelProfile{Provider: "stub", Model: "stub", SupportsInputAudio: true, SupportsInputVideo: true}
	p := mediaTestProvider{&planRuntimeProvider{responses: []*model.ModelResponse{
		{Status: "completed", Output: []model.ResponseOutputItem{
			model.OutputFunctionCall{CallID: "a", Name: "read_file", Arguments: `{"path":"a"}`},
			model.OutputFunctionCall{CallID: "v", Name: "read_file", Arguments: `{"path":"v"}`},
		}}, completedText("done"), completedText("again"),
	}}}
	rt, err := New(Config{Config: core.Config{Workspace: dir, StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": p}}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)
	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{"read", "recall"} {
		input, err := core.NewTaskInput(task)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input}); err != nil || res.Status != core.TaskCompleted {
			t.Fatalf("status %s: %v", res.Status, err)
		}
	}
	requests := p.snapshotRequests()
	if len(requests) != 3 {
		t.Fatalf("got %d requests", len(requests))
	}
	for index, req := range requests[1:] {
		var got []string
		for _, item := range req.Input.Items {
			if output, ok := item.(model.InputFunctionCallOutput); ok {
				for _, part := range output.Output.Parts {
					switch v := part.(type) {
					case model.InputAudio:
						got = append(got, v.Format+":"+v.Data)
					case model.InputVideo:
						got = append(got, v.Format+":"+v.Data)
					}
				}
			}
		}
		if !slices.Equal(got, []string{"mp3:" + base64.StdEncoding.EncodeToString([]byte(audio)), "mp4:" + base64.StdEncoding.EncodeToString([]byte(video))}) {
			t.Fatalf("wrong media in request %d", index+2)
		}
	}
}

func TestDuplicateCallIDCannotRepeatWrite(t *testing.T) {
	call := model.OutputFunctionCall{Name: "review_tool", CallID: "same", Arguments: "{}"}
	response := func(calls ...model.ResponseOutputItem) *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: calls}
	}
	for _, tc := range []struct {
		name      string
		responses []*model.ModelResponse
		want      int32
	}{
		{"same response", []*model.ModelResponse{response(call, call)}, 0},
		{"later round", []*model.ModelResponse{response(call), response(call)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w := &countingWriteTool{}
			p := &planRuntimeProvider{responses: tc.responses}
			rt := newPlanCodingRuntime(t, t.TempDir(), t.TempDir(), p, storageMemory.NewSessionStore(), tool.Registration{Tool: w, Metadata: tool.Metadata{Category: tool.Category{Name: "test", Description: "test"}, PermissionClass: tool.PermissionWorkspaceWrite, AlwaysVisible: true}})
			defer rt.Close(ctx)
			if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
				t.Fatal(err)
			}
			sess, err := rt.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			input, err := core.NewTaskInput("write")
			if err != nil {
				t.Fatal(err)
			}
			_, err = rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
			if err == nil || !strings.Contains(err.Error(), "duplicate tool call ID") || w.calls.Load() != tc.want {
				t.Fatalf("writes=%d want=%d error=%v", w.calls.Load(), tc.want, err)
			}
		})
	}
}

func TestFailedServiceUpdateKeepsPriorConfig(t *testing.T) {
	project, providers := testProjectWithProvider()
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: providers}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	defer rt.Close(context.Background())
	prior, priorAgent := rt.ProjectRuntimeConfig(), rt.SubagentConfig()
	if err := rt.MCP.Close(ctx); err != nil {
		t.Fatal(err)
	}
	servers, err := mcp.EncodeServers(map[string]mcp.ServerConfig{"example": {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:1"}})
	if err != nil {
		t.Fatal(err)
	}
	next := project
	next.Runtime.ContextWindow = prior.ContextWindow + 8192
	agent, err := subagent.EncodeConfig(subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 3})
	if err != nil {
		t.Fatal(err)
	}
	next.Extensions = map[string]json.RawMessage{mcp.ConfigKey: servers, subagent.ConfigKey: agent}
	if res, err := rt.ReloadProjectConfig(ctx, next, ""); err == nil || res.Reloaded {
		t.Fatal("accepted unavailable MCP manager")
	}
	if rt.ProjectRuntimeConfig() != prior || rt.SubagentConfig() != priorAgent {
		t.Fatal("partial reload")
	}
}

func TestReloadPreservesExplicitMCPServers(t *testing.T) {
	for _, empty := range []bool{false, true} {
		project, providers := testProjectWithProvider()
		servers := map[string]mcp.ServerConfig{}
		if !empty {
			servers["fixed"] = mcp.ServerConfig{Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:1"}
		}
		rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: providers}, MCPServers: servers, Memory: mcp.MemoryConfig{Disabled: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close(context.Background())
		delete(servers, "fixed")
		raw, err := mcp.EncodeServers(map[string]mcp.ServerConfig{"project": {Transport: mcp.TransportStreamableHTTP, URL: "http://127.0.0.1:2"}})
		if err != nil {
			t.Fatal(err)
		}
		project.Extensions = map[string]json.RawMessage{mcp.ConfigKey: raw}
		if _, err := rt.ReloadProjectConfig(t.Context(), project, ""); err != nil {
			t.Fatal(err)
		}
		got := rt.MCPServers()
		if empty && len(got) != 0 || !empty && (len(got) != 1 || got[0].Name != "fixed") {
			t.Fatal("overrode host server configuration")
		}
	}
}
