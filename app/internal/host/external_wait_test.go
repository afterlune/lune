package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type externalWaitHostTool struct {
	name     string
	waitID   string
	kind     string
	reason   string
	resumeAt *time.Time
	metadata json.RawMessage
	calls    atomic.Int32
}

func (t *externalWaitHostTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name:        t.name,
		Description: "Host tool that suspends awaiting external completion.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *externalWaitHostTool) Run(context.Context, json.RawMessage) publictool.Result {
	t.calls.Add(1)
	return publictool.Result{Err: &publictool.SuspendError{
		WaitID:   t.waitID,
		Kind:     t.kind,
		Reason:   t.reason,
		ResumeAt: t.resumeAt,
		Metadata: t.metadata,
	}}
}

func (t *externalWaitHostTool) registration() publictool.Registration {
	return publictool.Registration{
		Tool: t,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "host", Description: "Host test tools"},
			PermissionClass: publictool.PermissionWorkspaceRead,
			ReadOnly:        true,
			AlwaysVisible:   true,
		},
	}
}

func waitForExternalWaitRequest(t *testing.T, rt *SessionRuntime, events <-chan Event) ExternalWaitInfo {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("event stream closed before EventExternalWaitRequired")
			}
			if ev.Kind == EventExternalWaitRequired && ev.ExternalWait != nil {
				return *ev.ExternalWait
			}
		case <-deadline:
			pending, _ := rt.PendingRequests(context.Background())
			t.Fatalf("timed out waiting for EventExternalWaitRequired (pending=%#v)", pending)
		}
	}
}

func TestExternalWaitSuspendsAndResumesAcrossCoreRestart(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	resumeAt := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	waitTool := &externalWaitHostTool{
		name:     "await_ci",
		waitID:   "ci-build-99",
		kind:     "webhook",
		reason:   "waiting for CI webhook",
		resumeAt: &resumeAt,
		metadata: json.RawMessage(`{"pipeline":"main"}`),
	}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("call-wait-1", "await_ci", `{}`),
		hostTextResponse("CI webhook confirmed pass"),
	}}
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.Tools = []publictool.Registration{waitTool.registration()}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clientClosed := false
	t.Cleanup(func() {
		if !clientClosed {
			_ = client.Close(context.Background())
		}
	})
	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "trigger CI build and wait"),
		PermissionMode: PermissionFullAccess,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}

	waitInfo := waitForExternalWaitRequest(t, rt, events)
	if waitInfo.ToolCallID != "call-wait-1" || waitInfo.ToolInvocationID == "" {
		t.Fatal("missing original invocation")
	}
	first, err := rt.RecentRuntimeEvents(t.Context(), 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range first {
		if e.Kind == EventToolFinished {
			t.Fatal("premature finish")
		}
	}
	if waitInfo.WaitID != "ci-build-99" || waitInfo.Kind != "webhook" || waitInfo.Tool != "await_ci" {
		t.Fatalf("unexpected waitInfo = %#v", waitInfo)
	}
	if waitInfo.ResumeAt == nil || !waitInfo.ResumeAt.Equal(resumeAt) {
		t.Fatalf("waitInfo.ResumeAt = %v, want %v", waitInfo.ResumeAt, resumeAt)
	}
	if string(waitInfo.Metadata) != `{"pipeline":"main"}` {
		t.Fatalf("waitInfo.Metadata = %s, want {\"pipeline\":\"main\"}", waitInfo.Metadata)
	}
	if waitTool.calls.Load() != 1 {
		t.Fatalf("waitTool.calls = %d, want 1", waitTool.calls.Load())
	}

	// Simulate process restart while suspended.
	if err := rt.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	clientClosed = true

	reopened, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	reopenedRT, err := reopened.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := reopenedRT.PendingRequests(context.Background())
	if err != nil || len(pending) != 1 || pending[0].Kind != PendingExternalWaitRequest || pending[0].ExternalWait == nil {
		t.Fatalf("pending after restart = %#v, err=%v", pending, err)
	}
	if pending[0].ExternalWait.WaitID != "ci-build-99" {
		t.Fatalf("reopened wait ID = %q, want ci-build-99", pending[0].ExternalWait.WaitID)
	}

	if err := reopenedRT.CompleteExternalWait(context.Background(), waitInfo.ID, ExternalWaitResult{
		Output: `{"conclusion":"success"}`,
	}); err != nil {
		t.Fatalf("CompleteExternalWait: %v", err)
	}
	res, err := reopenedRT.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn after CompleteExternalWait = (%#v, %v), want TaskCompleted", res, err)
	}
	if waitTool.calls.Load() != 1 {
		t.Fatalf("waitTool re-ran after restart: calls=%d, want 1", waitTool.calls.Load())
	}
	view, err := reopenedRT.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var invocation string
	for _, e := range view.Entries {
		if e.CallEntryID != "" && e.Outcome.Kind == publicmodel.OutcomeSuccess {
			invocation = e.InvocationID
		}
	}
	history, err := reopenedRT.RecentRuntimeEvents(t.Context(), 100)
	if err != nil || invocation != waitInfo.ToolInvocationID {
		t.Fatal("missing tool outcome", err)
	}
	count := 0
	for _, ev := range history {
		if ev.Kind == EventToolFinished && ev.Tool.InvocationID == invocation {
			count++
			if ev.Tool.Outcome != publicmodel.OutcomeSuccess {
				t.Error("wrong final outcome", ev.Tool.Outcome)
			}
		}
	}
	if count != 1 {
		t.Fatalf("got %d finishes", count)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.seenRequests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(provider.seenRequests))
	}
	encodedSecond, _ := json.Marshal(provider.seenRequests[1].Input)
	if !strings.Contains(string(encodedSecond), "conclusion") {
		t.Fatalf("second model request missing resumed external wait output: %s", encodedSecond)
	}
}

func TestExternalWaitSuspendReceiptIsIdempotentAcrossCrashReplay(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	waitTool := &externalWaitHostTool{name: "await_ci", waitID: "idemp-wait"}
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, &scriptedHostProvider{}))
	cfg.Tools = []publictool.Registration{waitTool.registration()}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })

	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := publictool.WithCallIdentity(context.Background(), publictool.CallIdentity{
		SessionID:    saved.ID,
		RunID:        client.checkpoints.CheckpointID(saved.ID),
		ExecutionID:  "exec-1",
		InvocationID: "inv-suspend-1",
		AgentID:      "lead",
	})
	call := publicmodel.OutputFunctionCall{CallID: "call-s1", Name: "await_ci", Arguments: `{}`}

	// First execution suspends and saves the suspend receipt.
	_, firstErr := client.registry.ExecuteCallRecoverable(ctx, call)
	var firstSuspend *publictool.SuspendError
	if !errors.As(firstErr, &firstSuspend) || firstSuspend.WaitID != "idemp-wait" {
		t.Fatalf("first ExecuteCallRecoverable err = %v, want *SuspendError(idemp-wait)", firstErr)
	}
	if waitTool.calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", waitTool.calls.Load())
	}

	// Second execution with same InvocationID replays cached suspend receipt without re-running tool.
	_, secondErr := client.registry.ExecuteCallRecoverable(ctx, call)
	var secondSuspend *publictool.SuspendError
	if !errors.As(secondErr, &secondSuspend) || secondSuspend.WaitID != "idemp-wait" {
		t.Fatalf("second ExecuteCallRecoverable err = %v, want replayed *SuspendError", secondErr)
	}
	if waitTool.calls.Load() != 1 {
		t.Fatalf("replayed suspend invocation re-executed tool: calls=%d, want 1", waitTool.calls.Load())
	}
}

type suspendFaultStore struct {
	storage.InvocationStore
	storage.ResumeStore
	failSaveOutput  atomic.Bool
	failResumeInput atomic.Bool
}

func (s *suspendFaultStore) SaveToolInvocationOutput(ctx context.Context, runID, invocationID, status string, output json.RawMessage, write *taskdiff.Write, event json.RawMessage) error {
	if s.failSaveOutput.Swap(false) {
		return errors.New("injected save tool output failure")
	}
	return s.InvocationStore.SaveToolInvocationOutput(ctx, runID, invocationID, status, output, write, event)
}

func (s *suspendFaultStore) AdmitResume(ctx context.Context, a storage.ResumeAdmission) (storage.QueuedTurn, error) {
	if s.failResumeInput.Swap(false) {
		return storage.QueuedTurn{}, errors.New("injected resume persistence failure")
	}
	return s.ResumeStore.AdmitResume(ctx, a)
}

func TestExternalWaitFaultInjection(t *testing.T) {
	waitTool := &externalWaitHostTool{name: "await_ci", waitID: "fault-wait"}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{
		hostToolCallResponse("call-fault-1", "await_ci", `{}`),
		hostTextResponse("resumed after fault cleared"),
	}}
	workspace, stateDir := t.TempDir(), t.TempDir()
	cfg := testProtocolConfig(runtimeTestConfig(workspace, stateDir, provider))
	cfg.Tools = []publictool.Registration{waitTool.registration()}

	client, err := newTestCore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close(context.Background()) })
	faultStore := &suspendFaultStore{InvocationStore: client.invocations, ResumeStore: client.replies}
	client.invocations, client.replies = faultStore, faultStore

	saved, err := client.CreateSession(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Verify a failed invocation write surfaces as ErrToolInvocationPersistence before the tool can run.
	faultStore.failSaveOutput.Store(true)
	rec := storage.ToolInvocation{
		RunID:        client.checkpoints.CheckpointID(saved.ID),
		InvocationID: "inv-save-fail",
		SessionID:    saved.ID,
		ExecutionID:  "exec-save-fail",
		CallID:       "c-save-fail",
		Name:         "await_ci",
		Arguments:    json.RawMessage(`{}`),
	}
	if _, _, err := client.invocations.StartToolInvocation(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	_, saveErr := client.runAndSaveToolCall(context.Background(), rec, func(context.Context) (publicmodel.InputFunctionCallOutput, error) {
		return publicmodel.InputFunctionCallOutput{}, &publictool.SuspendError{WaitID: "w-save-fail"}
	})
	if !errors.Is(saveErr, ErrToolInvocationPersistence) {
		t.Fatalf("saveErr = %v, want ErrToolInvocationPersistence", saveErr)
	}

	// Verify AdmitResume failure keeps external wait pending until retry succeeds.
	rt, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	sub, err := rt.SubmitTurn(context.Background(), TurnRequest{
		Input:          mustSettingsTaskInput(t, "run fault wait"),
		PermissionMode: PermissionFullAccess,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	waitInfo := waitForExternalWaitRequest(t, rt, events)
	faultStore.failResumeInput.Store(true)
	if err := rt.CompleteExternalWait(context.Background(), waitInfo.ID, ExternalWaitResult{Output: "ok"}); err == nil {
		t.Fatal("expected injected AdmitResume error")
	}
	// Wait remains pending and retry succeeds.
	if err := rt.CompleteExternalWait(context.Background(), waitInfo.ID, ExternalWaitResult{Output: "ok"}); err != nil {
		t.Fatalf("CompleteExternalWait retry: %v", err)
	}
	res, err := rt.WaitTurn(context.Background(), sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn = (%#v, %v), want TaskCompleted", res, err)
	}
}

func TestBuildWaitEventsIncludesMixedSecondaryWaits(t *testing.T) {
	events := buildWaitEvents(
		"sess-1",
		"task-1",
		"exec-1",
		[]ApprovalRequest{{ID: "app-1", AgentID: "lead/a", Tool: "command"}},
		[]ExternalWaitInfo{{ID: "wait-1", WaitID: "wait-1", AgentID: "lead/b", Tool: "webhook"}},
	)
	if len(events) != 2 {
		t.Fatalf("buildWaitEvents count = %d, want 2", len(events))
	}
	if events[0].Kind != EventApprovalRequired || events[1].Kind != EventExternalWaitRequired {
		t.Fatalf("event kinds = [%s, %s], want approval, external_wait", events[0].Kind, events[1].Kind)
	}
}

func TestExternalWaitFailureSettlesOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wait := &externalWaitHostTool{name: "wait_ci", waitID: "ci"}
	provider := &scriptedHostProvider{responses: []*publicmodel.ModelResponse{hostToolCallResponse("call", "wait_ci", "{}"), hostTextResponse("CI failed")}}
	c := newProgrammaticCore(t, provider, wait.registration())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	stream := subscribeTestEvents(t, c, saved.ID)
	sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "test")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	pending := waitForExternalWaitRequest(t, rt, stream)
	if err := rt.CompleteExternalWait(ctx, pending.ID, ExternalWaitResult{Err: "private diagnostic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.WaitTurn(ctx, sub.ExecutionID); err != nil {
		t.Fatal(err)
	}
	view, err := rt.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	events, err := rt.RecentRuntimeEvents(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var failed, finished int
	for _, entry := range view.Entries {
		if entry.Outcome.Failed() && entry.InvocationID == pending.ToolInvocationID {
			failed++
		}
	}
	for _, e := range events {
		if e.Kind == EventToolFinished {
			raw, _ := json.Marshal(e)
			if !e.ToolFailed() || e.Tool.InvocationID != pending.ToolInvocationID || strings.Contains(string(raw), "private diagnostic") {
				t.Fatal("invalid failure event")
			}
			finished++
		}
	}
	if failed != 1 || finished != 1 || wait.calls.Load() != 1 {
		t.Fatal("expected one failure", failed, finished, wait.calls.Load())
	}
}
