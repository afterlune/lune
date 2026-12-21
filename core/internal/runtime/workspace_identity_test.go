package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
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

type dynamicWorkspaceIdentity struct {
	mu  sync.RWMutex
	id  string
	err error
}

func (d *dynamicWorkspaceIdentity) Resolve() (string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.id, d.err
}

func (d *dynamicWorkspaceIdentity) SetID(id string) {
	d.mu.Lock()
	d.id = id
	d.err = nil
	d.mu.Unlock()
}

func (d *dynamicWorkspaceIdentity) SetError(err error) {
	d.mu.Lock()
	d.err = err
	d.mu.Unlock()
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

	workspaceID := &dynamicWorkspaceIdentity{id: "opaque-id-1"}
	var prepared []*testWorkspaceRebind

	open := func() *Core {
		t.Helper()
		cfg := runtimeTestConfig(ws, stateDir, &scriptedHostProvider{})
		cfg.SessionStore = sessions
		cfg.GraphStore = graphs
		cfg.WorkspaceIdentityResolver = workspaceID.Resolve
		cfg.PrepareWorkspaceRebind = func(context.Context) (storage.WorkspaceRebind, error) {
			id, _ := workspaceID.Resolve()
			preparedRebind := &testWorkspaceRebind{identity: id}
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
	workspaceID.SetID("opaque-id-2")
	reopened := open()
	defer reopened.Close(ctx)

	if runtime, err := reopened.OpenSessionRuntime(ctx, saved.ID); err != nil {
		t.Fatalf("OpenSessionRuntime should allow inspection before rebind: %v", err)
	} else {
		_ = runtime.Close(ctx)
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
	if runtime, err := reopened.OpenSessionRuntime(ctx, "missing-id"); err != nil {
		t.Fatalf("missing WorkspaceIdentity open error = %v", err)
	} else {
		_ = runtime.Close(ctx)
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
	workspaceID.SetID("opaque-id-3")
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

	workspaceID.SetError(errors.New("identity backend down"))
	if _, err := reopened.OpenSessionRuntime(ctx, saved.ID); err == nil || !strings.Contains(err.Error(), "identity backend down") {
		t.Fatalf("failing resolver error = %v, want identity backend down", err)
	}
	workspaceID.SetID("   ")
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

func TestWorkspaceRebindLeavesOtherSessionsInspectableAndCleanable(t *testing.T) {
	ctx := context.Background()
	workspaceID := &dynamicWorkspaceIdentity{id: "opaque-id-1"}
	sessions := storageMemory.NewSessionStore()
	graphs := storageMemory.NewGraphStore()
	cfg := runtimeTestConfig("logical://workspace/queued-rebind", t.TempDir(), &scriptedHostProvider{})
	cfg.SessionStore = sessions
	cfg.GraphStore = graphs
	cfg.WorkspaceIdentityResolver = workspaceID.Resolve
	client, err := newRuntimeTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(ctx)
	first, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(storedTurnRequest{Input: json.RawMessage(`"queued"`)})
	if err != nil {
		t.Fatal(err)
	}
	queued := storage.QueuedTurn{
		SessionID: second.ID, QueueID: "queued-queue", ExecutionID: "queued-execution",
		Request: request, Status: storage.QueuedTurnQueued,
	}
	if _, _, err := client.sessions.EnqueueTurn(ctx, queued, mustMarshalEvent(Event{Kind: EventTaskQueued, SessionID: second.ID, QueueID: queued.QueueID, ExecutionID: queued.ExecutionID, Status: TaskQueued})); err != nil {
		t.Fatal(err)
	}

	workspaceID.SetID("opaque-id-2")
	if _, err := client.RebindSession(ctx, first.ID); err != nil {
		t.Fatalf("rebind first session: %v", err)
	}
	runtime, err := client.OpenSessionRuntime(ctx, second.ID)
	if err != nil {
		t.Fatalf("open mismatched session for recovery: %v", err)
	}
	input, err := NewTaskInput("new work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.SubmitTurn(ctx, TurnRequest{Input: input}, StartIfIdle); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("submit before rebind = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	if _, err := runtime.Recover(ctx); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("recover before rebind = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	if err := runtime.ResolveApprovalDecision(ctx, "approval-before-rebind", publictool.ApprovalAllowOnce); !errors.Is(err, ErrWorkspaceIdentityMismatch) {
		t.Fatalf("approval resolution before rebind = %v, want ErrWorkspaceIdentityMismatch", err)
	}
	if err := runtime.CancelQueuedTurn(ctx, queued.ExecutionID); err != nil {
		t.Fatalf("cancel queued work: %v", err)
	}
	if _, err := client.RebindSession(ctx, second.ID); err != nil {
		t.Fatalf("rebind after cleanup: %v", err)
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
	workspaceID := &dynamicWorkspaceIdentity{id: "id-1"}
	sessions := &failingWorkspaceSessionStore{SessionStore: storageMemory.NewSessionStore()}
	prepared := &testWorkspaceRebind{identity: "id-2"}
	cfg := runtimeTestConfig("logical://workspace/rebind", t.TempDir(), &scriptedHostProvider{})
	cfg.SessionStore = sessions
	cfg.GraphStore = storageMemory.NewGraphStore()
	cfg.WorkspaceIdentityResolver = workspaceID.Resolve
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
	workspaceID.SetID("id-2")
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
	workspaceID := &dynamicWorkspaceIdentity{id: "id-1"}
	prepared := &testWorkspaceRebind{identity: "id-2"}
	cfg := runtimeTestConfig("logical://workspace/drift", t.TempDir(), &scriptedHostProvider{})
	cfg.WorkspaceIdentityResolver = workspaceID.Resolve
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
	workspaceID.SetID("id-2")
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
