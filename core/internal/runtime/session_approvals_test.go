package runtime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	runtimepermission "github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestSessionApprovalPersistenceAndForkIsolation(t *testing.T) {
	provider := &scriptedHostProvider{}
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := Config{
		Workspace: workspace, StateDir: stateDir,
		Memory: MemoryConfig{Disabled: true},
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
	}
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}

	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}

	store := runtimepermission.NewSessionApprovalStore(nil)
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: session.ID})
	ctx = runtimepermission.WithSessionApprovalStore(ctx, store)

	toolReq := runtimepermission.PermissionRequest{
		Tool:        "custom_exec",
		Arguments:   json.RawMessage(`{"target": "build"}`),
		Fingerprint: "ws=/tmp;mode=workspace;shell=/bin/sh;toolchains=;sandbox=true",
	}

	// 1. Denial should not persist
	approvalID, resultChan := beginSessionToolApproval(t, client, session.ID, ctx, toolReq)
	if err := client.resolveApprovalDecision(context.Background(), session.ID, approvalID, publictool.ApprovalDeny); err != nil {
		t.Fatal(err)
	}
	if allowed := awaitApprovalResult(t, resultChan); allowed {
		t.Fatal("expected approval to be denied")
	}

	saved, err := client.GetSession(context.Background(), session.ID)
	if err != nil || len(saved.Approvals) != 0 {
		t.Fatalf("denial persisted approvals %#v, error %v", saved.Approvals, err)
	}

	// 2. Allowance should persist and be in memory store
	approvalID, resultChan = beginSessionToolApproval(t, client, session.ID, ctx, toolReq)
	if err := client.resolveApprovalDecision(context.Background(), session.ID, approvalID, publictool.ApprovalAllowSession); err != nil {
		t.Fatal(err)
	}
	if allowed := awaitApprovalResult(t, resultChan); !allowed {
		t.Fatal("expected approval to be allowed")
	}

	saved, err = client.GetSession(context.Background(), session.ID)
	if err != nil || len(saved.Approvals) != 1 || saved.Approvals[0].Tool != "custom_exec" {
		t.Fatalf("saved approvals = %#v, error %v", saved.Approvals, err)
	}
	if !store.Allows("custom_exec", json.RawMessage(`{"target":"build"}`), toolReq.Fingerprint) {
		t.Fatal("in-memory store did not record approved tool")
	}
	if store.Allows("custom_exec", json.RawMessage(`{"target":"build"}`), toolReq.Fingerprint+"-other") {
		t.Fatal("approval leaked across execution boundaries")
	}

	// 3. Fork does not inherit approvals
	forked, err := client.ForkSession(context.Background(), session.ID)
	if err != nil || len(forked.Approvals) != 0 {
		t.Fatalf("fork inherited approvals: %#v", forked.Approvals)
	}

	// 4. New session starts empty
	created, err := client.CreateSession(context.Background(), nil)
	if err != nil || len(created.Approvals) != 0 {
		t.Fatalf("new session approvals = %#v, error %v", created.Approvals, err)
	}

	// 5. Reopened Core keeps approvals
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	restored, err := reopened.GetSession(context.Background(), session.ID)
	if err != nil || len(restored.Approvals) != 1 || restored.Approvals[0].Tool != "custom_exec" {
		t.Fatalf("reopened approvals = %#v, error %v", restored.Approvals, err)
	}
	// The execution boundary has to survive persistence: without the fingerprint a
	// reloaded approval would be honored in any workspace, shell, or sandbox.
	if restored.Approvals[0].Fingerprint != toolReq.Fingerprint {
		t.Fatalf("reopened approval lost its boundary: %#v", restored.Approvals[0])
	}
	reloaded := runtimepermission.NewSessionApprovalStore(restored.Approvals)
	if !reloaded.Allows("custom_exec", json.RawMessage(`{"target":"build"}`), toolReq.Fingerprint) {
		t.Fatal("reloaded store dropped the approval")
	}
	if reloaded.Allows("custom_exec", json.RawMessage(`{"target":"build"}`), "ws=/elsewhere") {
		t.Fatal("reloaded approval leaked across execution boundaries")
	}
}

func TestAutoReviewToolRequest(t *testing.T) {
	safeResponse := hostTextResponse(`{"safe": true, "reason": "standard build task"}`)
	unsafeResponse := hostTextResponse(`{"safe": false, "reason": "destructive operation"}`)
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{safeResponse, unsafeResponse}}
	client := newProgrammaticCore(t, provider)

	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}

	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: session.ID})

	// 1. Safe tool call -> auto-review returns Decision=approve (single invocation, no persistent approval)
	toolReq := runtimepermission.PermissionRequest{
		Tool:      "command",
		Arguments: json.RawMessage(`{"command": "go build ./..."}`),
	}
	reviewRes, err := client.autoReviewToolRequest(ctx, toolReq)
	if err != nil {
		t.Fatalf("autoReviewToolRequest failed: %v", err)
	}
	if reviewRes.Decision != runtimepermission.AutoReviewApprove {
		t.Fatalf("expected auto-review to approve safe tool call, got %s", reviewRes.Decision)
	}
	instructions := provider.seenRequests[0].Instructions
	if strings.Contains(instructions, "You are") || !strings.Contains(instructions, "ask_user") || !strings.Contains(instructions, "uncertain") {
		t.Fatalf("unexpected approval instructions: %q", instructions)
	}

	saved, err := client.GetSession(context.Background(), session.ID)
	if err != nil || len(saved.Approvals) != 0 {
		t.Fatalf("saved approvals should be empty after auto review, got %#v", saved.Approvals)
	}

	// 2. Unsafe tool call -> auto-review returns Decision=ask_user
	unsafeToolReq := runtimepermission.PermissionRequest{
		Tool:      "command",
		Arguments: json.RawMessage(`{"command": "rm -rf /"}`),
	}
	reviewRes, err = client.autoReviewToolRequest(ctx, unsafeToolReq)
	if err != nil {
		t.Fatalf("autoReviewToolRequest failed: %v", err)
	}
	if reviewRes.Decision != runtimepermission.AutoReviewAskUser {
		t.Fatalf("expected auto-review to ask user for unsafe tool call, got %s", reviewRes.Decision)
	}
}

func TestAutoReviewToolRequestPlanModeInstructions(t *testing.T) {
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostTextResponse(`{"decision": "approve", "reason": "read-only health probe"}`),
		hostTextResponse(`{"decision": "approve", "reason": "standard build"}`),
	}}
	client := newProgrammaticCore(t, provider)
	session, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}

	baseCtx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{SessionID: session.ID})
	req := runtimepermission.PermissionRequest{
		Tool:      "web_fetch",
		Arguments: json.RawMessage(`{"url":"http://localhost/readyz"}`),
	}

	planCtx := runtimepermission.WithPlanMode(baseCtx, true)
	res, err := client.autoReviewToolRequest(planCtx, req)
	if err != nil || res.Decision != runtimepermission.AutoReviewApprove {
		t.Fatalf("plan auto-review = %+v, err=%v", res, err)
	}
	planReq := provider.seenRequests[0]
	if !strings.Contains(planReq.Instructions, "during Plan mode") || !strings.Contains(planReq.Instructions, "ONLY non-mutating") {
		t.Fatalf("plan auto-review missing Plan instructions: %q", planReq.Instructions)
	}
	encodedInput, _ := json.Marshal(planReq.Input)
	if !strings.Contains(string(encodedInput), "Mode: Plan (non-mutating planning)") {
		t.Fatalf("plan auto-review input missing Plan mode header: %s", encodedInput)
	}

	if _, err := client.autoReviewToolRequest(baseCtx, req); err != nil {
		t.Fatalf("normal auto-review failed: %v", err)
	}
	normalReq := provider.seenRequests[1]
	if strings.Contains(normalReq.Instructions, "during Plan mode") {
		t.Fatalf("normal auto-review leaked Plan instructions: %q", normalReq.Instructions)
	}
}

func beginSessionToolApproval(t *testing.T, client *Core, sessionID string, ctx context.Context, request runtimepermission.PermissionRequest) (string, <-chan bool) {
	t.Helper()
	result := make(chan bool, 1)
	go func() { result <- (client.requestApprovalDecision(ctx, request) != publictool.ApprovalDeny) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.RLock()
		for id, pending := range client.approvals {
			if pending.sessionID == sessionID {
				client.mu.RUnlock()
				return id, result
			}
		}
		client.mu.RUnlock()
		time.Sleep(time.Millisecond * 5)
	}
	t.Fatal("tool approval was not registered")
	return "", nil
}
