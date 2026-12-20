package rpcserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/afterlune/lune/core"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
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
		Memory:    core.MemoryConfig{Disabled: true},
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
				waitID = req.ExternalWait.WaitID
			}
		}
		if waitID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if waitID != "rpc-wait-1" {
		t.Fatalf("pending external waitId = %q, want rpc-wait-1", waitID)
	}

	completeReply := rpc.call(t, "externalWait.complete", map[string]any{
		"sessionId": session.ID,
		"waitId":    waitID,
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
