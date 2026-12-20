package rpcserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/coder/websocket"
)

func TestPermissionRPCAndMaxMode(t *testing.T) {
	runtimeCore, err := core.New(core.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		Memory:    core.MemoryConfig{Disabled: true},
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
	}), new(map[string]bool))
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
