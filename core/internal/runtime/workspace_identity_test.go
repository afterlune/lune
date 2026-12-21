package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/core/storage"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	publictool "github.com/afterlune/lune/core/tool"
)

type testWorkspaceRebind struct {
	identity string
	commits  atomic.Int32
	aborts   atomic.Int32
}

func (r *testWorkspaceRebind) Identity() string { return r.identity }
func (r *testWorkspaceRebind) Commit()          { r.commits.Add(1) }
func (r *testWorkspaceRebind) Abort()           { r.aborts.Add(1) }

type failingWorkspaceSessionStore struct {
	storage.SessionStore
}

type sharedMemorySessionStore struct {
	storage.SessionStore
}

func (sharedMemorySessionStore) Capabilities() []string { return []string{"durable", "shared"} }

func (s *failingWorkspaceSessionStore) ReplaceDataIfUnchanged(context.Context, string, string, json.RawMessage, json.RawMessage) (bool, error) {
	return false, errors.New("persist failed")
}

func TestWorkspaceIdentityMismatchBlocksAndRebindClearsAuthorizations(t *testing.T) {
	ctx := context.Background()
	ws := "logical://workspace/alpha"
	stateDir := t.TempDir()
	sessions := storageMemory.NewSessionStore()
	graphs := storageMemory.NewGraphStore()

	currentID := "opaque-id-1"
	var resolverErr error
	var prepared []*testWorkspaceRebind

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
		cfg.PrepareWorkspaceRebind = func(context.Context) (storage.WorkspaceRebind, error) {
			preparedRebind := &testWorkspaceRebind{identity: currentID}
			prepared = append(prepared, preparedRebind)
			return preparedRebind, nil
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
	entries, err := reopened.ListSessionIndex(ctx, true)
	if err != nil || len(entries) != 1 || !entries[0].RequiresRebind {
		t.Fatalf("ListSessionIndex before rebind = %+v, err=%v", entries, err)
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
	if len(prepared) != 1 || prepared[0].commits.Load() != 1 || prepared[0].aborts.Load() != 0 {
		t.Fatalf("prepared rebind = %#v, want one commit", prepared)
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
	entries, err = reopened.ListSessionIndex(ctx, true)
	if err != nil || len(entries) != 2 {
		t.Fatalf("ListSessionIndex after rebind = %+v, err=%v", entries, err)
	}
	for _, entry := range entries {
		if entry.ID == saved.ID && entry.RequiresRebind {
			t.Fatalf("rebound session still requires rebind: %+v", entries)
		}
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
	if len(prepared) != 2 || prepared[1].commits.Load() != 1 || prepared[1].aborts.Load() != 0 {
		t.Fatalf("second prepared rebind = %#v, want one commit", prepared)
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

func TestWorkspaceRebindRequiresGlobalIdle(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 1), release: make(chan struct{})}
	released := false
	defer func() {
		if !released {
			close(provider.release)
		}
	}()
	client, err := newRuntimeTestCore(runtimeTestConfig(t.TempDir(), t.TempDir(), provider))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())

	first, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	input, err := NewTaskInput("hold")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.RunTask(context.Background(), TaskRequest{SessionID: first.ID, Input: input})
		done <- err
	}()
	select {
	case <-provider.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not enter the provider")
	}

	if _, err := client.RebindSession(context.Background(), second.ID); !errors.Is(err, storage.ErrWorkspaceBusy) {
		t.Fatalf("RebindSession while another session runs = %v, want ErrWorkspaceBusy", err)
	}
	close(provider.release)
	released = true
	if err := <-done; err != nil {
		t.Fatalf("blocked task: %v", err)
	}
}

func TestSharedWorkspaceStoreRequiresCoordinator(t *testing.T) {
	cfg := runtimeTestConfig("logical://workspace/shared", t.TempDir(), &scriptedHostProvider{})
	cfg.SessionStore = sharedMemorySessionStore{SessionStore: storageMemory.NewSessionStore()}
	if _, err := newRuntimeTestCore(cfg); err == nil || !strings.Contains(err.Error(), "workspace coordinator") {
		t.Fatalf("shared store without coordinator error = %v", err)
	}
	cfg.WorkspaceCoordinator = storageMemory.NewWorkspaceCoordinator()
	client, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatalf("shared store with coordinator: %v", err)
	}
	_ = client.Close(context.Background())
}

func TestWorkspaceRebindAbortsPreparedBindingWhenPersistFails(t *testing.T) {
	currentID := "id-1"
	sessions := &failingWorkspaceSessionStore{SessionStore: storageMemory.NewSessionStore()}
	prepared := &testWorkspaceRebind{identity: "id-2"}
	cfg := runtimeTestConfig("logical://workspace/rebind", t.TempDir(), &scriptedHostProvider{})
	cfg.SessionStore = sessions
	cfg.GraphStore = storageMemory.NewGraphStore()
	cfg.WorkspaceIdentityResolver = func() (string, error) { return currentID, nil }
	cfg.PrepareWorkspaceRebind = func(context.Context) (storage.WorkspaceRebind, error) {
		return prepared, nil
	}
	client, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	currentID = "id-2"
	if _, err := client.RebindSession(context.Background(), saved.ID); err == nil || !strings.Contains(err.Error(), "persist failed") {
		t.Fatalf("RebindSession error = %v, want persist failed", err)
	}
	if prepared.commits.Load() != 0 || prepared.aborts.Load() != 1 {
		t.Fatalf("commits=%d aborts=%d, want 0/1", prepared.commits.Load(), prepared.aborts.Load())
	}
	if got := client.WorkspaceIdentity(); got != "id-1" {
		t.Fatalf("Core.WorkspaceIdentity() = %q after failed commit, want id-1", got)
	}
}

func TestCreateSessionRejectsLiveWorkspaceDriftUntilRebind(t *testing.T) {
	currentID := "id-1"
	prepared := &testWorkspaceRebind{identity: "id-2"}
	cfg := runtimeTestConfig("logical://workspace/drift", t.TempDir(), &scriptedHostProvider{})
	cfg.WorkspaceIdentityResolver = func() (string, error) { return currentID, nil }
	cfg.PrepareWorkspaceRebind = func(context.Context) (storage.WorkspaceRebind, error) { return prepared, nil }
	client, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(context.Background())
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	currentID = "id-2"
	if _, err := client.CreateSession(context.Background(), nil); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("CreateSession after drift = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	if _, err := client.RebindSession(context.Background(), saved.ID); err != nil {
		t.Fatalf("RebindSession after drift: %v", err)
	}
	if _, err := client.CreateSession(context.Background(), nil); err != nil {
		t.Fatalf("CreateSession after rebind: %v", err)
	}
}
