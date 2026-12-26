package core

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestSessionApprovalPersistenceAndForkIsolation(t *testing.T) {
	provider := &scriptedHostProvider{}
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := Config{
		Workspace: workspace, StateDir: stateDir,
		SessionStore: storageMemory.NewSessionStore(),
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
	}
	client, err := newTestCore(config)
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
	reopened, err := newTestCore(config)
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

func beginSessionToolApproval(t *testing.T, client *Core, sessionID string, ctx context.Context, request runtimepermission.PermissionRequest) (string, <-chan bool) {
	t.Helper()
	result := make(chan bool, 1)
	go func() { result <- (client.requestApprovalDecision(ctx, request) != publictool.ApprovalDeny) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		client.mu.RLock()
		for id, pending := range client.tasks.pending(sessionID) {
			if pending.identity.SessionID == sessionID {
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

func TestLiveApprovalCannotChangeExecutionMode(t *testing.T) {
	c := newProgrammaticCore(t, &scriptedHostProvider{})
	s, err := c.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := publictool.WithCallIdentity(t.Context(), publictool.CallIdentity{SessionID: s.ID})
	ctx = publictool.WithPermissionMode(ctx, string(PermissionWorkspace))
	id, result := beginSessionToolApproval(t, c, s.ID, ctx, runtimepermission.PermissionRequest{Tool: "live"})
	if err = c.resolveApprovalLimited(ctx, s.ID, id, publictool.ApprovalAllowOnce, PermissionReadOnly); err == nil || err.Error() != "live tool call exceeds the current permission limit" {
		t.Fatal(err)
	}
	if err = c.resolveApprovalLimited(ctx, s.ID, id, publictool.ApprovalDeny, PermissionReadOnly); err != nil || awaitApprovalResult(t, result) {
		t.Fatal("denial unavailable", err)
	}
}
