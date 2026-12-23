package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestTurnResponseTextValidationAndQueuePauseResume(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	echoTool := &countedHostTool{name: "host_echo", permissionClass: publictool.PermissionNetwork}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("call-1", "host_echo", `{}`),
		hostTextResponse(`{"status":"ok"}`),
	}}
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.Tools = []publictool.Registration{echoTool.registration()}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}

	invalidRequests := []*publicmodel.ResponseText{
		{Format: publicmodel.ResponseTextFormat{Type: "xml"}},
		{Format: publicmodel.ResponseTextFormat{Type: publicmodel.TextFormatJSONSchema, Schema: json.RawMessage(`{"type":"object"}`)}},
		{Format: publicmodel.ResponseTextFormat{Type: publicmodel.TextFormatJSONSchema, Name: "bad", Schema: json.RawMessage(`{invalid`)}},
	}
	for i, bad := range invalidRequests {
		if _, err := rt.SubmitTurn(context.Background(), TurnRequest{
			Input:        mustSettingsTaskInput(t, "invalid"),
			ResponseText: bad,
		}, StartIfIdle); err == nil {
			t.Fatalf("invalidRequests[%d] unexpectedly succeeded", i)
		}
	}

	strict := true
	schema := json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}`)
	events := subscribeTestEvents(t, client, saved.ID)
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "run echo then return json"),
		PermissionMode: PermissionWorkspace,
		ResponseText: &publicmodel.ResponseText{
			Format: publicmodel.ResponseTextFormat{
				Type:   publicmodel.TextFormatJSONSchema,
				Name:   "status_result",
				Schema: schema,
				Strict: &strict,
			},
		},
	}, StartIfIdle)
	if err != nil {
		t.Fatalf("SubmitTurn: %v", err)
	}

	approval := waitForApprovalRequest(t, rt, events)
	if err := rt.ResolveApprovalDecision(context.Background(), approval.ID, publictool.ApprovalAllowOnce); err != nil {
		t.Fatalf("ResolveApprovalDecision: %v", err)
	}
	res, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil {
		t.Fatalf("WaitTurn: %v", err)
	}
	if res.Status != TaskCompleted {
		t.Fatalf("status = %v, want completed", res.Status)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.seenRequests) != 2 {
		t.Fatalf("requests = %d, want 2 (before and after pause)", len(provider.seenRequests))
	}
	for i, req := range provider.seenRequests {
		if req.Text == nil || req.Text.Format.Type != publicmodel.TextFormatJSONSchema || req.Text.Format.Name != "status_result" {
			t.Fatalf("request[%d].Text = %#v, want json_schema status_result", i, req.Text)
		}
		if req.Text.Format.Strict == nil || !*req.Text.Format.Strict {
			t.Fatalf("request[%d].Text.Strict = %v, want true", i, req.Text.Format.Strict)
		}
		if strings.TrimSpace(string(req.Text.Format.Schema)) != string(schema) {
			t.Fatalf("request[%d].Text.Schema = %s, want %s", i, req.Text.Format.Schema, schema)
		}
	}
}
