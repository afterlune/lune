package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// faultySessionStore wraps a real store and fails selected durable writes so a
// test can prove that a storage outage never becomes duplicated or lost work.
type faultySessionStore struct {
	storage.TurnStore
	storage.InvocationStore
	storage.ResumeStore
	storage.CheckpointStore
	discardFailures, cleanupFailures atomic.Int32
	approvalFailures                 atomic.Int32
	toolStartFailures                atomic.Int32
}

func (s *faultySessionStore) CompleteQueuedTurn(ctx context.Context, turn storage.TurnCompletion) (int64, error) {
	if turn.Status == string(TaskDiscarded) && consumeInjectedFailure(&s.discardFailures) {
		return 0, errors.New("injected discard failure")
	}
	return s.TurnStore.CompleteQueuedTurn(ctx, turn)
}

func (s *faultySessionStore) DeleteCheckpoint(ctx context.Context, id, execution string, revision uint64) error {
	if consumeInjectedFailure(&s.cleanupFailures) {
		return errors.New("injected cleanup failure")
	}
	return s.CheckpointStore.DeleteCheckpoint(ctx, id, execution, revision)
}

func consumeInjectedFailure(counter *atomic.Int32) bool {
	for {
		remaining := counter.Load()
		if remaining <= 0 {
			return false
		}
		if counter.CompareAndSwap(remaining, remaining-1) {
			return true
		}
	}
}

func (s *faultySessionStore) AdmitToolApproval(ctx context.Context, sessionID, workspace, executionID string, input storage.ResumeInput, mutate func(json.RawMessage) (json.RawMessage, error)) (bool, error) {
	if consumeInjectedFailure(&s.approvalFailures) {
		return false, errors.New("injected approval persistence failure")
	}
	return s.ResumeStore.AdmitToolApproval(ctx, sessionID, workspace, executionID, input, mutate)
}

func (s *faultySessionStore) StartToolInvocation(ctx context.Context, invocation storage.ToolInvocation) (storage.ToolInvocation, bool, error) {
	if consumeInjectedFailure(&s.toolStartFailures) {
		return storage.ToolInvocation{}, false, errors.New("injected tool invocation persistence failure")
	}
	return s.InvocationStore.StartToolInvocation(ctx, invocation)
}

func newFaultyRuntime(t *testing.T, provider publicmodel.Provider, tools ...publictool.Registration) (*Core, *faultySessionStore, Config) {
	t.Helper()
	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.Tools = tools
	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	// Wrap the durable store the Core already opened so every later write goes
	// through the fault injector; the Core keeps ownership of the underlying DB.
	faulty := &faultySessionStore{TurnStore: client.queue.store, ResumeStore: client.replies, InvocationStore: client.invocations, CheckpointStore: client.checkpoints.Store}
	client.checkpoints.Store = faulty
	client.queue.store, client.replies, client.invocations = faulty, faulty, faulty
	return client, faulty, cfg
}

// TestApprovalStoreFailureKeepsApprovalPending proves that a failed approval
// write neither runs the tool nor drops the pending approval.
func TestApprovalStoreFailureKeepsApprovalPending(t *testing.T) {
	echoTool := &countedHostTool{name: "host_echo", permissionClass: publictool.PermissionNetwork}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("call-approval", "host_echo", `{}`),
		hostTextResponse("completed"),
	}}
	client, faulty, _ := newFaultyRuntime(t, provider, echoTool.registration())

	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "run host_echo"),
		PermissionMode: PermissionWorkspace,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	approval := waitForApprovalRequest(t, rt, events)

	faulty.approvalFailures.Store(1)
	if err := rt.ResolveApprovalDecision(context.Background(), approval.ID, publictool.ApprovalAllowOnce); err == nil {
		t.Fatal("approval decision succeeded despite the injected store failure")
	}
	if calls := echoTool.calls.Load(); calls != 0 {
		t.Fatalf("tool ran %d time(s) without a durable approval record", calls)
	}
	pending, err := rt.PendingRequests(context.Background())
	if err != nil || len(pending) != 1 || pending[0].Approval == nil || pending[0].Approval.ID != approval.ID {
		t.Fatalf("approval was lost after the failure: %#v, err=%v", pending, err)
	}

	if err := rt.ResolveApprovalDecision(context.Background(), approval.ID, publictool.ApprovalAllowOnce); err != nil {
		t.Fatalf("retry after the store recovered: %v", err)
	}
	res, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("turn after retry = %#v, err=%v", res, err)
	}
	if calls := echoTool.calls.Load(); calls != 1 {
		t.Fatalf("tool calls = %d, want exactly 1", calls)
	}
}

// TestToolInvocationStoreFailureDoesNotRunTool proves that a tool never executes
// without a durable invocation record, so a retry cannot double-execute it.
func TestToolInvocationStoreFailureDoesNotRunTool(t *testing.T) {
	readTool := &countedHostTool{name: "host_read", permissionClass: publictool.PermissionWorkspaceRead}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("call-first", "host_read", `{}`),
		hostToolCallResponse("call-second", "host_read", `{}`),
		hostTextResponse("first done"),
		hostTextResponse("second done"),
	}}
	client, faulty, _ := newFaultyRuntime(t, provider, readTool.registration())

	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}

	faulty.toolStartFailures.Store(1)
	first, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "read something"),
		PermissionMode: PermissionWorkspace,
	}, StartIfIdle)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if res, err := rt.WaitTurn(context.Background(), first.ExecutionID); err == nil && res.Status == TaskCompleted {
		t.Fatalf("turn completed despite the failed invocation record: %#v", res)
	}
	if calls := readTool.calls.Load(); calls != 0 {
		t.Fatalf("tool ran %d time(s) without a durable invocation record", calls)
	}

	second, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "read something else"),
		PermissionMode: PermissionWorkspace,
	}, StartIfIdle)
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if res, err := rt.WaitTurn(context.Background(), second.ExecutionID); err != nil || res.Status != TaskCompleted {
		t.Fatalf("second turn = %#v, err=%v", res, err)
	}
	if calls := readTool.calls.Load(); calls != 1 {
		t.Fatalf("tool calls after recovery = %d, want exactly 1", calls)
	}
}
