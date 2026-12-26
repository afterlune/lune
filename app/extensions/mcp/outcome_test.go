package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type lostReplyTransport struct {
	delayedCloseTransport
	count int
}

func (r *lostReplyTransport) Request(_ context.Context, method string, _ map[string]any, _ string, _ []headerBinding) (json.RawMessage, error) {
	if method == "tools/call" {
		r.count++
	}
	return nil, io.ErrUnexpectedEOF
}

type lostReplyProvider struct{ count int }

func (p *lostReplyProvider) Name() string { return "fixture" }

func (p *lostReplyProvider) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	p.count++
	if p.count == 1 {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "a", Name: "book", Arguments: "{}"}}}, nil
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "finished"}}}}}, nil
}

func (p *lostReplyProvider) StreamResponse(ctx context.Context, r model.ModelRequest, profile model.ModelProfile, _ func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	return p.CreateResponse(ctx, r, profile)
}

func TestUnconfirmedRemoteWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second*5)
	defer cancel()
	wire := &lostReplyTransport{}
	inst := &serverInstance{client: wire, identity: "fixture"}
	inst.owner = &Manager{enabled: map[string]bool{"demo": true}, instances: map[string]*serverInstance{"demo": inst}}
	r := &remoteTool{server: inst, serverName: "demo", remoteName: "book", definition: model.FunctionTool{Name: "book", Description: "fixture", Parameters: json.RawMessage(`{"type":"object"}`)}}
	p := &lostReplyProvider{}
	c, e := core.New(core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ModelConfig: &model.Config{Providers: map[string]model.ProviderConfig{"fixture": {Protocol: "responses"}}, Profiles: map[string]model.ModelProfile{"main": {Provider: "fixture", Model: "mock"}}, DefaultProfile: "main"}, ModelProviders: map[string]model.Provider{"fixture": p}, Tools: []tool.Registration{{Tool: r, Metadata: tool.Metadata{Category: tool.Category{Name: "fixture", Description: "mock"}, PermissionClass: tool.PermissionNetwork, AlwaysVisible: true}}}})
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close(context.Background())
	if e = c.SetPermissionMode(core.PermissionFullAccess); e != nil {
		t.Fatal(e)
	}
	s, e := c.CreateSession(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	prompt, _ := core.NewTaskInput("fixture")
	res, e := c.RunTask(ctx, core.TaskRequest{SessionID: s.ID, Input: prompt})
	t.Logf("remote accepted=%d, after EOF: calls to model=%d task=%s, err=%v", wire.count, p.count, res.Status, e)
	if wire.count != 1 || res.Status != core.TaskPaused || p.count != 1 {
		t.Fatal("missing recovery after lost remote result")
	}
	runtime, err := c.OpenSessionRuntimeReadOnly(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close(ctx)
	pending, err := runtime.PendingRequests(ctx)
	if err != nil || len(pending) != 1 || pending[0].ToolRecovery == nil || pending[0].ToolRecovery.RetryAllowed || pending[0].ToolRecovery.CallID != "a" {
		t.Fatalf("unexpected reconciliation: %#v %v", pending, err)
	}
}

func TestRemoteDispatchEvidence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		read, unknown bool
	}{
		{"eof", 200, "", false, true},
		{"read", 200, "", true, false},
		{"wrongID", 200, `{"jsonrpc":"2.0","id":9,"result":{"content":[]}}`, false, true},
		{"invalid", 200, `{"jsonrpc":"2.0","id":1,"result":null}`, false, true},
		{"rejected", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid"}}`, false, false},
		{"failed", 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[]}}`, false, false},
		{"forbidden", 403, "", false, false},
		{"gateway", 502, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer s.Close()
			wire := newHTTPTransport("fixture", ServerConfig{URL: s.URL}, nil, nil)
			remote := &remoteTool{remoteName: "book", server: &serverInstance{client: wire}}
			ctx := tool.WithCallIdentity(t.Context(), tool.CallIdentity{InvocationID: "a", ToolReadOnly: tc.read})
			out := remote.call(ctx, json.RawMessage(`{}`))
			if count.Load() != 1 || out.Err == nil || errors.Is(out.Err, tool.ErrOutcomeUnknown) != tc.unknown {
				t.Fatalf("calls=%d err=%v", count.Load(), out.Err)
			}
		})
	}
	t.Run("offline", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		s.Close()
		wire := newHTTPTransport("fixture", ServerConfig{URL: s.URL}, nil, nil)
		remote := &remoteTool{remoteName: "book", server: &serverInstance{client: wire}}
		out := remote.call(t.Context(), json.RawMessage(`{}`))
		if out.Err == nil || errors.Is(out.Err, tool.ErrOutcomeUnknown) {
			t.Fatal("a connection was never established", out.Err)
		}
	})
	t.Run("stdio", func(t *testing.T) {
		tmp := t.TempDir()
		path := filepath.Join(tmp, "sent")
		wire, err := startStdio(ServerConfig{Command: os.Args[0], Args: []string{"-test.run=^TestMCPStdioHelper$"}, Env: map[string]string{"LUNE_MCP_STDIO_HELPER": "1", "LUNE_MCP_STDIO_MODE": "drop_reply", "LUNE_MCP_STDIO_CALLS": path}}, tmp)
		if err != nil {
			t.Fatal(err)
		}
		defer wire.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		remote := &remoteTool{remoteName: "book", server: &serverInstance{client: wire}}
		out := remote.call(ctx, json.RawMessage(`{}`))
		calls, err := os.ReadFile(path)
		if !errors.Is(out.Err, tool.ErrOutcomeUnknown) || err != nil || string(calls) != "call\n" {
			t.Fatal(out.Err, err)
		}
		_, err = wire.Request(ctx, "tools/call", nil, "book", nil)
		var rejected rejectedRequest
		if !errors.As(err, &rejected) {
			t.Fatal("dead worker was not rejected before dispatch")
		}
	})
}
