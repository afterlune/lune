package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/internal/bootstrap"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/coder/websocket"
)

func TestPermissionRPCAndMaxMode(t *testing.T) {
	runtimeCore, err := core.New(core.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
			Profiles:       map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}},
			DefaultProfile: "fixture",
		},
		ModelProviders: map[string]model.Provider{"fixture": &rpcBarrierProvider{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtimeCore.Close(context.Background()) })
	if err := runtimeCore.SetPermissionMode(core.PermissionWorkspace); err != nil {
		t.Fatal(err)
	}

	service, err := NewWithOptions(runtimeCore, "perm-token", ServerOptions{
		MaxPermissionMode: core.PermissionWorkspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	t.Cleanup(server.Close)
	rpc := dialTestRPC(t, server.URL, "perm-token", server.Certificate())
	t.Cleanup(rpc.close)

	var hello struct {
		PermissionMode string   `json:"permissionMode"`
		Capabilities   []string `json:"capabilities"`
	}
	decodeResult(t, rpc.call(t, "runtime.hello", map[string]any{"clientName": "Test", "clientVersion": "0.1"}), &hello)
	if hello.PermissionMode != string(core.PermissionWorkspace) {
		t.Fatalf("hello permissionMode = %q, want workspace", hello.PermissionMode)
	}
	if !slices.Contains(hello.Capabilities, "permission.manage") {
		t.Fatalf("missing permission.manage capability: %v", hello.Capabilities)
	}
	if !slices.Contains(hello.Capabilities, "session.permission") {
		t.Fatalf("missing session.permission capability: %v", hello.Capabilities)
	}

	var created struct {
		ID       string `json:"id"`
		Settings struct {
			PermissionMode string `json:"permissionMode"`
		} `json:"settings"`
	}
	decodeResult(t, rpc.call(t, "session.create", map[string]any{}), &created)
	if created.ID == "" || created.Settings.PermissionMode != "workspace" {
		t.Fatalf("new session permission settings = %+v", created)
	}

	var sessionMode struct {
		Mode        string   `json:"mode"`
		DefaultMode string   `json:"defaultMode"`
		MaxMode     string   `json:"maxMode"`
		Modes       []string `json:"modes"`
	}
	decodeResult(t, rpc.call(t, "session.permission.get", map[string]any{"sessionId": created.ID}), &sessionMode)
	if sessionMode.Mode != "workspace" || sessionMode.DefaultMode != "workspace" || sessionMode.MaxMode != "workspace" {
		t.Fatalf("session.permission.get = %+v", sessionMode)
	}

	var sessionUpdated struct {
		Mode string `json:"mode"`
	}
	decodeResult(t, rpc.call(t, "session.permission.set", map[string]any{"sessionId": created.ID, "mode": "read-only"}), &sessionUpdated)
	if sessionUpdated.Mode != "read-only" {
		t.Fatalf("session.permission.set = %+v", sessionUpdated)
	}
	decodeResult(t, rpc.call(t, "session.setSettings", map[string]any{
		"sessionId": created.ID,
		"settings":  map[string]any{"modelProfile": "fixture"},
	}), new(map[string]any))
	decodeResult(t, rpc.call(t, "session.permission.get", map[string]any{"sessionId": created.ID}), &sessionMode)
	if sessionMode.Mode != "read-only" {
		t.Fatalf("session.setSettings without permissionMode reset the permission: %+v", sessionMode)
	}
	if reply := rpc.call(t, "session.permission.set", map[string]any{"sessionId": created.ID, "mode": "full-access"}); reply.Error == nil {
		t.Fatal("expected session full-access to be rejected when maxMode is workspace")
	}
	if reply := rpc.call(t, "session.permission.set", map[string]any{"sessionId": created.ID, "mode": "auto"}); reply.Error == nil {
		t.Fatal("expected retired auto mode to be rejected")
	}

	var current struct {
		Mode    string   `json:"mode"`
		Modes   []string `json:"modes"`
		MaxMode string   `json:"maxMode"`
	}
	decodeResult(t, rpc.call(t, "permission.get", map[string]any{}), &current)
	if current.Mode != "workspace" || current.MaxMode != "workspace" || len(current.Modes) != 2 {
		t.Fatalf("permission.get = %+v", current)
	}

	var updated struct {
		Mode string `json:"mode"`
	}
	decodeResult(t, rpc.call(t, "permission.set", map[string]any{"mode": "workspace"}), &updated)
	if updated.Mode != "workspace" || runtimeCore.PermissionMode() != core.PermissionWorkspace {
		t.Fatalf("permission.set workspace = %+v, core=%s", updated, runtimeCore.PermissionMode())
	}

	if reply := rpc.call(t, "permission.set", map[string]any{"mode": "full-access"}); reply.Error == nil {
		t.Fatal("expected full-access to be rejected when maxMode is workspace")
	}
	if reply := rpc.call(t, "permission.set", map[string]any{"mode": "auto"}); reply.Error == nil {
		t.Fatal("expected retired auto mode to be rejected")
	}
	if reply := rpc.call(t, "permission.set", map[string]any{"mode": "bogus"}); reply.Error == nil {
		t.Fatal("expected bogus permission mode to be rejected")
	}

	// Verify burst pipelined RPCs are not rejected with request limit reached.
	const burst = 24
	for i := 1; i <= burst; i++ {
		frame, marshalErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1000 + i, "method": "permission.get", "params": map[string]any{}})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := rpc.conn.Write(rpc.ctx, websocket.MessageText, frame); writeErr != nil {
			t.Fatalf("pipelined write %d: %v", i, writeErr)
		}
	}
	for i := 1; i <= burst; i++ {
		_, data, readErr := rpc.conn.Read(rpc.ctx)
		if readErr != nil {
			t.Fatalf("pipelined read %d: %v", i, readErr)
		}
		var reply testRPCReply
		if decErr := json.Unmarshal(data, &reply); decErr != nil {
			t.Fatalf("pipelined decode %d: %v", i, decErr)
		}
		if reply.Error != nil {
			t.Fatalf("pipelined RPC %d failed: %+v", i, reply.Error)
		}
	}
}

func TestRPCInspectionLeavesDormantSessionUntouched(t *testing.T) {
	ctx := t.Context()
	store := memory.NewSessionStore()
	defer store.Close()
	provider := &rpcQuestionProvider{}
	client, err := core.New(core.Config{Workspace: t.TempDir(), SessionStore: store, ModelConfig: &model.Config{
		Providers:      map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
		Profiles:       map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}},
		DefaultProfile: "fixture",
	}, ModelProviders: map[string]model.Provider{"fixture": provider}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	saved, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetSessionPermissionMode(ctx, saved.ID, core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	queued := storage.QueuedTurn{SessionID: saved.ID, QueueID: "q", ExecutionID: "e", Request: json.RawMessage(`{"input":"deferred"}`)}
	if _, _, err := store.EnqueueTurn(ctx, queued, json.RawMessage("{}")); err != nil {
		t.Fatal(err)
	}
	key := rand.Text()
	service, err := NewWithOptions(client, key, ServerOptions{MaxPermissionMode: core.PermissionReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	defer server.Close()
	rpc := dialTestRPC(t, server.URL, key, server.Certificate())
	defer rpc.close()
	for _, method := range []string{"runtime.state", "runtime.pending", "goal.get", "command.list", "session.permission.get", "session.get", "session.history"} {
		reply := rpc.call(t, method, map[string]any{"sessionId": saved.ID})
		if reply.Error != nil {
			t.Fatal(method, reply.Error)
		}
		if method == "session.permission.get" {
			var mode struct{ Mode string }
			decodeResult(t, reply, &mode)
			if mode.Mode != "read-only" {
				t.Fatalf("uncapped permission: %s", mode.Mode)
			}
		}
		rows, err := store.QueuedTurns(ctx, saved.ID)
		if err != nil || len(rows) != 1 || rows[0].Status != storage.QueuedTurnQueued {
			t.Fatalf("%s ran pending work: %v %v", method, rows, err)
		}
	}
	after, err := client.GetSession(ctx, saved.ID)
	if err != nil || after.Settings.PermissionMode != string(core.PermissionFullAccess) {
		t.Fatal("inspection rewrote saved permissions", err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.calls != 0 {
		t.Fatalf("inspection invoked model %d times", provider.calls)
	}
}

func TestGoalRPCUsesServerCeilingAcrossManagers(t *testing.T) {
	provider := &rpcBarrierProvider{tools: make(chan []model.ResponseTool, 2), entered: make(chan struct{}, 2), release: make(chan struct{}), cancelled: make(chan struct{}, 2)}
	rt, err := bootstrap.New(bootstrap.Config{Config: core.Config{
		Workspace: t.TempDir(), StateDir: t.TempDir(), ModelConfig: &model.Config{
			Providers: map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
			Profiles:  map[string]model.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}}, DefaultProfile: "fixture",
		}, ModelProviders: map[string]model.Provider{"fixture": provider},
	}, Memory: mcp.MemoryConfig{Disabled: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown(context.Background())
	session, err := rt.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.SetSessionPermissionMode(t.Context(), session.ID, core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	key := rand.Text()
	service, err := NewWithOptions(rt.Core, key, ServerOptions{MaxPermissionMode: core.PermissionReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	defer server.Close()
	rpc := dialTestRPC(t, server.URL, key, server.Certificate())
	defer rpc.close()
	for _, method := range []string{"goal.create", "goal.resume"} {
		args := map[string]any{"sessionId": session.ID}
		if method == "goal.create" {
			args["objective"] = "review"
			args["noInteractiveDecisions"] = true
		}
		var g goals.Goal
		decodeResult(t, rpc.call(t, method, args), &g)
		if g.PermissionLimit != "read-only" || !g.NoInteractiveDecisions {
			t.Fatalf("%s: lost ceiling or interaction restriction", method)
		}
		select {
		case defs := <-provider.tools:
			for _, def := range defs {
				if fn, ok := def.(model.FunctionTool); ok && (fn.Name == "write_file" || fn.Name == "edit_file" || fn.Name == "command") {
					t.Fatalf("%s exposed %s", method, fn.Name)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not reach model", method)
		}
		decodeResult(t, rpc.call(t, "goal.pause", map[string]any{"sessionId": session.ID}), &g)
		if g.Status != goals.StatusPaused {
			t.Fatal(g.Status)
		}
	}
}

func TestQueuedReplacementCeiling(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p := &rpcBarrierProvider{entered: make(chan struct{}, 3), release: make(chan struct{})}
	c, e := core.New(core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ModelConfig: &model.Config{Providers: map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}}, Profiles: map[string]model.ModelProfile{"main": {Provider: "fixture", Model: "mock"}}, DefaultProfile: "main"}, ModelProviders: map[string]model.Provider{"fixture": p}})
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close(context.Background())
	ss, e := c.CreateSession(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	rt, e := c.OpenSessionRuntime(ctx, ss.ID)
	if e != nil {
		t.Fatal(e)
	}
	defer rt.Close(context.Background())
	defer close(p.release)
	prompt, _ := core.NewTaskInput("fixture")
	req := core.TurnRequest{Input: prompt, PermissionMode: core.PermissionWorkspace}
	_, e = rt.SubmitTurn(ctx, req, core.StartIfIdle)
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-p.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sub, e := rt.SubmitTurn(ctx, req, core.QueueInput)
	if e != nil {
		t.Fatal(e)
	}
	server, e := NewWithOptions(c, "", ServerOptions{MaxPermissionMode: core.PermissionReadOnly})
	if e != nil {
		t.Fatal(e)
	}
	conn := &connection{server: server, ctx: ctx}
	preview, e := rt.QueuedInput(ctx, sub.ExecutionID)
	if e != nil {
		t.Fatal(e)
	}
	replacement, _ := json.Marshal(map[string]string{"sessionId": ss.ID, "executionId": sub.ExecutionID, "input": "new text", "version": preview.Version})
	_, e2 := conn.dispatch("turn.replaceQueued", replacement)
	if e2 != nil {
		t.Fatal(e2)
	}
	rows, e := c.QueuedTurns(ctx, ss.ID)
	if e != nil || len(rows) != 2 {
		t.Fatal(e)
	}
	var x struct {
		Input string `json:"input"`
		Mode  string `json:"permission_override"`
		Limit string `json:"permission_limit"`
	}
	if e = json.Unmarshal(rows[1].Request, &x); e != nil {
		t.Fatal(e)
	}
	t.Logf("server ceiling=%s, stored after edit=%+v", server.maxPermissionMode, x)
	if x.Input != "new text" || x.Mode != "read-only" || x.Limit != "read-only" {
		t.Error("caller restriction not preserved after edit")
	}
}

func TestInteractiveWorkspacePreference(t *testing.T) {
	client, err := core.New(core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ModelConfig: &model.Config{
		Providers:      map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}},
		Profiles:       map[string]model.ModelProfile{"primary": {Provider: "fixture", Model: "one"}, "other": {Provider: "fixture", Model: "two"}},
		DefaultProfile: "primary"}, ModelProviders: map[string]model.Provider{"fixture": &rpcBarrierProvider{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	saved := make(chan string, 2)
	service, err := NewWithOptions(client, "fixture", ServerOptions{MaxPermissionMode: core.PermissionReadOnly, Preferences: &SessionPreferences{
		Load: func() (core.SessionSettings, string, error) {
			return core.SessionSettings{ModelProfile: "other", ReasoningEffort: "low", PermissionMode: "full-access"}, "", nil
		},
		SelectModel: func(profile string) error { saved <- profile; return nil }, SetEffort: func(effort string) error { return context.Canceled },
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(service)
	defer server.Close()
	rpc := dialTestRPC(t, server.URL, "fixture", server.Certificate())
	defer rpc.close()
	var preview sessionSummary
	decodeResult(t, rpc.call(t, "session.defaults", map[string]any{}), &preview)
	if preview.ID != "" || preview.Settings.ModelProfile != "other" || preview.Settings.ReasoningEffort != "low" || stringValue(preview.Settings.PermissionMode) != "read-only" {
		t.Fatal("draft inherited incorrect settings or access")
	}
	var noSessions []sessionSummary
	decodeResult(t, rpc.call(t, "session.list", map[string]any{}), &noSessions)
	if len(noSessions) != 0 {
		t.Fatal("preview created a session")
	}
	var plain, draft sessionSummary
	decodeResult(t, rpc.call(t, "session.create", map[string]any{}), &plain)
	decodeResult(t, rpc.call(t, "session.create", map[string]any{"interactive": true}), &draft)
	if plain.Settings.ModelProfile != "primary" || draft.Settings.ModelProfile != "other" || draft.Settings.ReasoningEffort != "low" || stringValue(draft.Settings.PermissionMode) != "read-only" {
		t.Fatal("incorrect preferences or inherited authority")
	}
	var res map[string]any
	decodeResult(t, rpc.call(t, "session.setSettings", map[string]any{"sessionId": draft.ID, "rememberModel": true, "settings": map[string]any{"modelProfile": "primary", "reasoningEffort": "high"}}), &res)
	select {
	case got := <-saved:
		if got != "primary" {
			t.Fatal(got)
		}
	default:
		t.Fatal("choice not saved")
	}
	otherClient := dialTestRPC(t, server.URL, "fixture", server.Certificate())
	defer otherClient.close()
	patch := func(rpcName string, fields map[string]any) sessionSummary {
		t.Helper()
		target := rpc
		if rpcName == "other" {
			target = otherClient
		}
		var result sessionSummary
		decodeResult(t, target.call(t, "session.setSettings", map[string]any{"sessionId": draft.ID, "settings": fields}), &result)
		return result
	}
	patch("first", map[string]any{"contextWindow": 64000, "maxOutputTokens": 4096, "autoCompact": false})
	after := patch("other", map[string]any{"reasoningEffort": ""})
	if after.Settings.MaxOutputTokens == nil || *after.Settings.MaxOutputTokens != 4096 || after.Settings.ModelProfile != "primary" || after.Settings.ReasoningEffort != "" || after.Settings.AutoCompact == nil || *after.Settings.AutoCompact || after.Settings.ContextWindow == nil || *after.Settings.ContextWindow != 64000 || stringValue(after.Settings.PermissionMode) != "read-only" {
		t.Fatal("partial edit lost other settings", after.Settings)
	}
	if reply := rpc.call(t, "session.setSettings", map[string]any{"sessionId": draft.ID, "settings": map[string]any{"permissionMode": "full-access", "modelProfile": "other"}}); reply.Error == nil {
		t.Fatal("exceeded ceiling")
	}
	after = patch("first", map[string]any{"contextWindow": nil, "maxOutputTokens": nil})
	if after.Settings.MaxOutputTokens != nil || after.Settings.ContextWindow != nil || after.Settings.ModelProfile != "primary" || after.Settings.AutoCompact == nil {
		t.Fatal("invalid reset or partial unauthorized update")
	}

	decodeResult(t, rpc.call(t, "session.setSettings", map[string]any{"sessionId": draft.ID, "rememberEffort": true, "settings": map[string]any{"reasoningEffort": "medium"}}), &res)
	committed, err := client.GetSession(t.Context(), draft.ID)
	if err != nil || committed.Settings.ReasoningEffort != "medium" || res["notice"] == nil {
		t.Fatal("failure to save defaults hid a committed change", err)
	}

}
