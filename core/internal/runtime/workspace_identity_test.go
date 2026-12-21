package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/storage"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	publictool "github.com/afterlune/lune/core/tool"
)

func TestWorkspaceIdentityMismatchBlocksAndRebindClearsAuthorizations(t *testing.T) {
	ctx := context.Background()
	ws := "logical://workspace/alpha"
	stateDir := t.TempDir()
	sessions := storageMemory.NewSessionStore()
	graphs := storageMemory.NewGraphStore()

	currentID := "opaque-id-1"
	var resolverErr error
	rebindCalls := 0

	open := func() *Core {
		t.Helper()
		cfg := runtimeTestConfig(ws, stateDir, &scriptedHostProvider{})
		cfg.SessionStore = sessions
		cfg.GraphStore = graphs
		cfg.WorkspaceIdentityResolver = func() (string, error) {
			if resolverErr != nil {
				return "", resolverErr
			}
			return currentID, nil
		}
		cfg.OnWorkspaceRebind = func(context.Context) error {
			rebindCalls++
			return nil
		}
		client, err := newRuntimeTestCore(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return client
	}

	first := open()
	saved, err := first.CreateSession(ctx, json.RawMessage(`[{"type":"message","role":"user","content":"hi"}]`))
	if err != nil {
		_ = first.Close(ctx)
		t.Fatal(err)
	}
	if saved.WorkspaceIdentity != "opaque-id-1" {
		_ = first.Close(ctx)
		t.Fatalf("saved.WorkspaceIdentity = %q, want opaque-id-1", saved.WorkspaceIdentity)
	}
	if err := first.addSessionApproval(ctx, saved.ID, publictool.SessionApproval{Tool: "command", Fingerprint: "fp-1"}); err != nil {
		_ = first.Close(ctx)
		t.Fatal(err)
	}
	if err := first.addSessionPathGrant(ctx, saved.ID, publictool.PathGrant{Path: t.TempDir(), Access: publictool.PathRead}); err != nil {
		_ = first.Close(ctx)
		t.Fatal(err)
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate workspace identity replacement.
	currentID = "opaque-id-2"
	reopened := open()
	defer reopened.Close(ctx)

	if _, err := reopened.OpenSessionRuntime(ctx, saved.ID); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("OpenSessionRuntime error = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	input, err := NewTaskInput("continue")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.RunTask(ctx, TaskRequest{SessionID: saved.ID, Input: input}); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("RunTask error = %v, want ErrWorkspaceIdentityMismatch", err)
	}

	// Session missing workspace_identity must fail closed when identity is active.
	missingData, _ := json.Marshal(Session{
		ID:          "missing-id",
		Workspace:   ws,
		DataVersion: CurrentSessionDataVersion,
		History:     json.RawMessage("null"),
	})
	if err := sessions.Create(ctx, storage.Snapshot{ID: "missing-id", Workspace: ws, Data: missingData}); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.OpenSessionRuntime(ctx, "missing-id"); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("missing WorkspaceIdentity error = %v, want ErrWorkspaceIdentityMismatch", err)
	}

	// Rebind updates session, Core.WorkspaceIdentity, registry identity, hook, and clears auth.
	rebound, err := reopened.RebindSession(ctx, saved.ID)
	if err != nil {
		t.Fatalf("RebindSession: %v", err)
	}
	if rebindCalls != 1 {
		t.Fatalf("OnWorkspaceRebind called %d times, want 1", rebindCalls)
	}
	if rebound.WorkspaceIdentity != "opaque-id-2" {
		t.Fatalf("rebound.WorkspaceIdentity = %q, want opaque-id-2", rebound.WorkspaceIdentity)
	}
	if reopened.WorkspaceIdentity() != "opaque-id-2" {
		t.Fatalf("Core.WorkspaceIdentity() = %q, want opaque-id-2", reopened.WorkspaceIdentity())
	}
	if len(rebound.Approvals) != 0 || len(rebound.PathGrants) != 0 {
		t.Fatalf("RebindSession kept authorizations: approvals=%+v grants=%+v", rebound.Approvals, rebound.PathGrants)
	}
	if rt, err := reopened.OpenSessionRuntime(ctx, saved.ID); err != nil {
		t.Fatalf("OpenSessionRuntime after rebind: %v", err)
	} else {
		_ = rt.Close(ctx)
	}

	// Simulate resolver changing live while Core stays open, then failing/returning empty.
	currentID = "opaque-id-3"
	rebound2, err := reopened.RebindSession(ctx, saved.ID)
	if err != nil {
		t.Fatalf("second RebindSession: %v", err)
	}
	if rebound2.WorkspaceIdentity != "opaque-id-3" || reopened.WorkspaceIdentity() != "opaque-id-3" {
		t.Fatalf("live rebind did not update Core identity: session=%q core=%q", rebound2.WorkspaceIdentity, reopened.WorkspaceIdentity())
	}
	if rebindCalls != 2 {
		t.Fatalf("OnWorkspaceRebind called %d times, want 2", rebindCalls)
	}

	resolverErr = errors.New("identity backend down")
	if _, err := reopened.OpenSessionRuntime(ctx, saved.ID); err == nil || !strings.Contains(err.Error(), "identity backend down") {
		t.Fatalf("failing resolver error = %v, want identity backend down", err)
	}
	resolverErr = nil
	currentID = "   "
	if _, err := reopened.OpenSessionRuntime(ctx, saved.ID); err == nil || !strings.Contains(err.Error(), "empty identity") {
		t.Fatalf("empty resolver error = %v, want empty identity", err)
	}
}

func TestWorkspaceIdentityResolverFailsClosedAtStartup(t *testing.T) {
	ws := "logical://workspace/beta"
	stateDir := t.TempDir()

	cfgErr := runtimeTestConfig(ws, stateDir, &scriptedHostProvider{})
	cfgErr.WorkspaceIdentityResolver = func() (string, error) {
		return "", errors.New("boom")
	}
	if _, err := newRuntimeTestCore(cfgErr); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("startup with failing resolver error = %v, want boom", err)
	}

	cfgEmpty := runtimeTestConfig(ws, stateDir, &scriptedHostProvider{})
	cfgEmpty.WorkspaceIdentityResolver = func() (string, error) {
		return "   ", nil
	}
	if _, err := newRuntimeTestCore(cfgEmpty); err == nil || !strings.Contains(err.Error(), "empty identity") {
		t.Fatalf("startup with empty resolver error = %v, want empty identity", err)
	}
}
