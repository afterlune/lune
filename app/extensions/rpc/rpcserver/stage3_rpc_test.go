package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type rpcStage3Provider struct {
	mu           sync.Mutex
	seenRequests []publicmodel.ModelRequest
	responses    []*publicmodel.ModelResponse
}

func (*rpcStage3Provider) Name() string { return "fixture" }

func (p *rpcStage3Provider) CreateResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seenRequests = append(p.seenRequests, req)
	if len(p.responses) == 0 {
		return rpcTextResponse(), nil
	}
	resp := p.responses[0]
	p.responses = p.responses[1:]
	return resp, nil
}

func (p *rpcStage3Provider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	resp, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, err
}

type rpcSuspendTool struct{}

func (rpcSuspendTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        "rpc_wait",
		Description: "Suspend for external wait RPC test.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (rpcSuspendTool) Run(context.Context, json.RawMessage) publictool.Result {
	return publictool.Result{Err: &publictool.SuspendError{
		WaitID: "rpc-wait-1",
		Kind:   "webhook",
		Reason: "awaiting rpc completion",
	}}
}

func TestRPCResponseTextAndExternalWaitComplete(t *testing.T) {
	provider := &rpcStage3Provider{responses: []*publicmodel.ModelResponse{
		{
			Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputFunctionCall{CallID: "call-rpc-1", Name: "rpc_wait", Arguments: `{}`},
			},
		},
		{
			Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputMessage{
					Role:    publicmodel.RoleAssistant,
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: `{"done":true}`}},
				},
			},
		},
	}}
	config := core.Config{
		Workspace: t.TempDir(),
		StateDir:  t.TempDir(),
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"fixture": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}},
			DefaultProfile: "fixture",
		},
		ModelProviders: map[string]publicmodel.Provider{"fixture": provider},
		Tools: []publictool.Registration{{
			Tool: rpcSuspendTool{},
			Metadata: publictool.Metadata{
				Category:        publictool.Category{Name: "ext", Description: "RPC stage 3 test tool"},
				PermissionClass: publictool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		}},
	}
	client, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	service, err := New(client, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewTLSServer(service)
	t.Cleanup(httpServer.Close)

	rpc := dialTestRPC(t, httpServer.URL, "test-token", httpServer.Certificate())
	t.Cleanup(rpc.close)
	if reply := rpc.call(t, "runtime.hello", map[string]any{"clientName": "stage3-test"}); reply.Error != nil {
		t.Fatalf("runtime.hello: %#v", reply.Error)
	}

	var session struct {
		ID string `json:"id"`
	}
	decodeResult(t, rpc.call(t, "session.create", map[string]any{}), &session)

	strict := true
	subReply := rpc.call(t, "turn.submit", map[string]any{
		"sessionId":    session.ID,
		"submissionId": "sub-stage3-1",
		"input":        "wait and emit json",
		"responseText": map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"name":   "rpc_status",
				"strict": strict,
				"schema": json.RawMessage(`{"type":"object","properties":{"done":{"type":"boolean"}},"required":["done"],"additionalProperties":false}`),
			},
		},
	})
	if subReply.Error != nil {
		t.Fatalf("turn.submit: %#v", subReply.Error)
	}
	var submission struct {
		ExecutionID string `json:"executionId"`
	}
	decodeResult(t, subReply, &submission)

	// Poll runtime.pending until external_wait appears.
	deadline := time.Now().Add(5 * time.Second)
	var waitID string
	for time.Now().Before(deadline) {
		var pending []core.PendingRequest
		decodeResult(t, rpc.call(t, "runtime.pending", map[string]any{"sessionId": session.ID}), &pending)
		for _, req := range pending {
			if req.Kind == core.PendingExternalWaitRequest && req.ExternalWait != nil {
				if req.ExternalWait.WaitID != "rpc-wait-1" {
					t.Fatal("missing tool correlation ID")
				}
				waitID = req.ExternalWait.ID
			}
		}
		if waitID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if waitID == "" || waitID == "rpc-wait-1" {
		t.Fatal("missing host request identity")
	}
	stale := rpc.call(t, "externalWait.complete", map[string]any{"sessionId": session.ID, "requestId": "rpc-wait-1", "output": "stale"})
	if stale.Error == nil {
		t.Fatal("correlation ID must not complete an external wait")
	}

	completeReply := rpc.call(t, "externalWait.complete", map[string]any{
		"sessionId": session.ID,
		"requestId": waitID,
		"output":    "webhook delivered",
	})
	if completeReply.Error != nil {
		t.Fatalf("externalWait.complete: %#v", completeReply.Error)
	}

	var waitResult core.TurnResult
	decodeResult(t, rpc.call(t, "turn.wait", map[string]any{
		"sessionId":   session.ID,
		"executionId": submission.ExecutionID,
	}), &waitResult)
	if waitResult.Status != core.TaskCompleted {
		t.Fatalf("turn.wait status = %v, want completed", waitResult.Status)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.seenRequests) != 2 {
		t.Fatalf("seenRequests = %d, want 2", len(provider.seenRequests))
	}
	for i, req := range provider.seenRequests {
		if req.Text == nil || req.Text.Format.Name != "rpc_status" || req.Text.Format.Type != publicmodel.TextFormatJSONSchema {
			t.Fatalf("seenRequests[%d].Text = %#v, want json_schema rpc_status", i, req.Text)
		}
	}
	encodedSecond, _ := json.Marshal(provider.seenRequests[1].Input)
	if !strings.Contains(string(encodedSecond), "webhook delivered") {
		t.Fatalf("second request input missing completed wait payload: %s", encodedSecond)
	}
}

func TestRPCApprovalCeilingOnTakeover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider := &rpcStage3Provider{responses: []*publicmodel.ModelResponse{{Status: "completed", Output: []publicmodel.ResponseOutputItem{publicmodel.OutputFunctionCall{CallID: "network", Name: "rpc_wait", Arguments: "{}"}}}}}
	c, err := core.New(core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ModelConfig: &publicmodel.Config{
		Providers: map[string]publicmodel.ProviderConfig{"fixture": {Protocol: "responses"}}, Profiles: map[string]publicmodel.ModelProfile{"fixture": {Provider: "fixture", Model: "fixture-model"}}, DefaultProfile: "fixture",
	}, ModelProviders: map[string]publicmodel.Provider{"fixture": provider}, Tools: []publictool.Registration{{Tool: rpcSuspendTool{}, Metadata: publictool.Metadata{Category: publictool.Category{Name: "ext", Description: "test"}, PermissionClass: publictool.PermissionNetwork, AlwaysVisible: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	session, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	input, err := core.NewTaskInput("run")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, core.TurnRequest{Input: input, PermissionMode: core.PermissionWorkspace}, core.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	token := rand.Text()
	server, err := NewWithOptions(c, token, ServerOptions{MaxPermissionMode: core.PermissionReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewTLSServer(server)
	defer httpServer.Close()
	rpc := dialTestRPC(t, httpServer.URL, token, httpServer.Certificate())
	defer rpc.close()
	var id string
	for id == "" {
		pending, err := rt.PendingRequests(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) > 0 && pending[0].Approval != nil {
			id = pending[0].Approval.ID
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	resolve := func(decision publictool.ApprovalDecision) testRPCReply {
		return rpc.call(t, "approval.resolve", map[string]any{"sessionId": session.ID, "id": id, "decision": decision})
	}
	if reply := resolve(publictool.ApprovalAllowSession); reply.Error == nil {
		t.Fatal("read-only client granted network access")
	}
	if reply := resolve(publictool.ApprovalDeny); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	if result, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil || result.Status != core.TaskCompleted {
		t.Fatal(result.Status, err)
	}
}
