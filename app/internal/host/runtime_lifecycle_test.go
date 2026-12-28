package core

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	internaltool "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func TestSessionLockIsExclusivePerSessionAndReleased(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := sessionLockTestConfig(workspace, stateDir)
	first, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New first Core: %v", err)
	}
	second, err := newTestCore(config)
	if err != nil {
		t.Fatalf("New second Core with shared StateDir: %v", err)
	}
	defer first.Close(context.Background())
	defer second.Close(context.Background())

	sessionA, err := first.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("create session A: %v", err)
	}
	sessionB, err := first.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatalf("create session B: %v", err)
	}
	runtimeA, err := first.OpenSessionRuntime(context.Background(), sessionA.ID)
	if err != nil {
		t.Fatalf("open session A in first Core: %v", err)
	}
	runtimeB, err := second.OpenSessionRuntime(context.Background(), sessionB.ID)
	if err != nil {
		t.Fatalf("open different session in second Core: %v", err)
	}
	if _, err := second.OpenSessionRuntime(context.Background(), sessionA.ID); !errors.Is(err, ErrSessionInUse) {
		t.Fatalf("open session A in second Core error = %v, want ErrSessionInUse", err)
	}
	if err := second.SetSessionTitle(context.Background(), sessionA.ID, "raced update"); !errors.Is(err, ErrSessionInUse) {
		t.Fatalf("mutate session A in second Core error = %v, want ErrSessionInUse", err)
	}

	if err := runtimeA.Close(context.Background()); err != nil {
		t.Fatalf("close session A runtime: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		first.mu.RLock()
		held := first.ownsSessionLocked(sessionA.ID)
		first.mu.RUnlock()
		if !held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for session A lock release")
		}
		time.Sleep(time.Millisecond)
	}
	reopened, err := second.OpenSessionRuntime(context.Background(), sessionA.ID)
	if err != nil {
		t.Fatalf("open session A after release: %v", err)
	}
	if err := reopened.Close(context.Background()); err != nil {
		t.Fatalf("close reopened session A: %v", err)
	}
	if err := runtimeB.Close(context.Background()); err != nil {
		t.Fatalf("close session B runtime: %v", err)
	}
}

func TestCoreInitializationFailureDoesNotBlockAnotherInstance(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	invalid := sessionLockTestConfig(workspace, stateDir)
	invalid.Tools = []publictool.Registration{{}}
	if _, err := newTestCore(invalid); err == nil {
		t.Fatal("New with an invalid tool registration succeeded")
	}

	valid, err := newTestCore(sessionLockTestConfig(workspace, stateDir))
	if err != nil {
		t.Fatalf("New after failed initialization: %v", err)
	}
	if err := valid.Close(context.Background()); err != nil {
		t.Fatalf("close Core after failed initialization: %v", err)
	}
}

func TestConcurrentCoreInitializationSharedStateDir(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := sessionLockTestConfig(workspace, stateDir)
	start := make(chan struct{})
	type result struct {
		client *Core
		err    error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			client, err := newTestCore(config)
			results <- result{client: client, err: err}
		}()
	}
	close(start)
	var opened []*Core
	for range 2 {
		result := <-results
		if result.err != nil {
			for _, existing := range opened {
				_ = existing.Close(context.Background())
			}
			t.Fatalf("concurrent Core.New: %v", result.err)
		}
		opened = append(opened, result.client)
	}
	for _, client := range opened {
		if err := client.Close(context.Background()); err != nil {
			t.Errorf("close concurrently initialized Core: %v", err)
		}
	}
}

func TestCoreCloseReleasesOpenSessionLock(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := sessionLockTestConfig(workspace, stateDir)
	first, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := first.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.OpenSessionRuntime(context.Background(), saved.ID); err != nil {
		t.Fatal(err)
	}
	second, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(context.Background())
	if _, err := second.OpenSessionRuntime(context.Background(), saved.ID); !errors.Is(err, ErrSessionInUse) {
		t.Fatalf("open session while first Core owns it = %v, want ErrSessionInUse", err)
	}
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	runtime, err := second.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("open session after Core.Close: %v", err)
	}
	if err := runtime.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestClosedRuntimeKeepsLockUntilActiveWorkFinishes(t *testing.T) {
	workspace, stateDir := t.TempDir(), t.TempDir()
	config := sessionLockTestConfig(workspace, stateDir)
	first, err := newTestCore(config)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newTestCore(config)
	if err != nil {
		_ = first.Close(context.Background())
		t.Fatal(err)
	}
	defer first.Close(context.Background())
	defer second.Close(context.Background())
	saved, err := first.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := first.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	first.tasks.start(TaskState{SessionID: saved.ID, TaskID: "busy-task", Status: TaskRunning}, nil)
	first.mu.Unlock()
	if err := runtime.Close(context.Background()); err != nil {
		t.Fatalf("close runtime while task is active: %v", err)
	}
	if _, err := second.OpenSessionRuntime(context.Background(), saved.ID); !errors.Is(err, ErrSessionInUse) {
		t.Fatalf("open session while detached task runs = %v, want ErrSessionInUse", err)
	}
	first.mu.Lock()
	first.tasks.end(saved.ID, "busy-task")
	first.mu.Unlock()
	if err := first.queue.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := first.releasePendingSessionLock(saved.ID); err != nil {
		t.Fatalf("release idle session lock after task: %v", err)
	}
	reopened, err := second.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatalf("open session after task finished: %v", err)
	}
	if err := reopened.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptTaskStopsProviderAndCancelsExecution(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 2), release: make(chan struct{})}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	events := subscribeTestEvents(t, client, saved.ID)
	input, err := NewTaskInput("wait for the provider")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: input})
		done <- err
	}()

	select {
	case <-provider.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not reach provider")
	}
	started, ok := client.runningTask(saved.ID)
	if !ok || started.Status != TaskRunning {
		t.Fatalf("task state before cancellation = %#v, ok=%t", started, ok)
	}
	if err := client.Close(context.Background()); err == nil {
		t.Fatal("Close succeeded while a task was running")
	}
	if !interruptTestTask(t, client, saved.ID) {
		t.Fatal("CancelTask returned false for a running task")
	}
	if !interruptTestTask(t, client, saved.ID) {
		state := lastTestResult(t, client, saved.ID)
		if state.Status != TaskCancelled || state.ExecutionID != started.ExecutionID {
			t.Fatalf("repeated interrupt returned false before the task reached a terminal state: %#v", state)
		}
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunTask error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTask did not stop after cancellation")
	}
	cancelled := lastTestResult(t, client, saved.ID)
	if cancelled.Status != TaskCancelled || cancelled.ExecutionID != started.ExecutionID {
		t.Fatalf("task state after cancellation = %#v, want cancelled with execution %q", cancelled, started.ExecutionID)
	}
	if interruptTestTask(t, client, saved.ID) {
		t.Fatal("CancelTask returned true after the task exited")
	}
	cancelledEventTimer := time.NewTimer(5 * time.Second)
	defer cancelledEventTimer.Stop()
	for {
		select {
		case event := <-events:
			if event.Kind == EventTaskFinished && event.SessionID == saved.ID && event.Status == TaskCancelled {
				return
			}
		case <-cancelledEventTimer.C:
			t.Fatal("missing EventTaskFinished with cancelled status")
		}
	}
}

func TestCancelTaskOnlyStopsSelectedSession(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 2), release: make(chan struct{}, 1)}
	client := newProgrammaticCore(t, provider)
	first, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	start := func(sessionID, prompt string, done chan<- error) {
		input, err := NewTaskInput(prompt)
		if err != nil {
			done <- err
			return
		}
		_, err = client.RunTask(ctx, TaskRequest{SessionID: sessionID, Input: input})
		done <- err
	}
	go start(first.ID, "first session", firstDone)
	go start(second.ID, "second session", secondDone)
	for range 2 {
		select {
		case <-provider.entered:
		case <-ctx.Done():
			t.Fatal("both tasks did not reach the provider")
		}
	}
	if !interruptTestTask(t, client, first.ID) {
		t.Fatal("CancelTask returned false for the first session")
	}
	select {
	case err := <-firstDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first RunTask error = %v, want context.Canceled", err)
		}
	case <-ctx.Done():
		t.Fatal("first session did not stop")
	}
	provider.release <- struct{}{}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second RunTask: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("second session did not finish")
	}
	firstState := lastTestResult(t, client, first.ID)
	secondState := lastTestResult(t, client, second.ID)
	if firstState.Status != TaskCancelled || secondState.Status != TaskCompleted {
		t.Fatalf("task states after selective cancellation: first=%q second=%q", firstState.Status, secondState.Status)
	}
}

func TestFinishingTaskDoesNotClearNextSessionTaskCancellation(t *testing.T) {
	provider := &barrierHostProvider{entered: make(chan string, 2), release: make(chan struct{}, 1)}
	client := newProgrammaticCore(t, provider)
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	var eventMu sync.Mutex
	var firstTaskID string
	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	clientEvents := subscribeTestEvents(t, client, saved.ID)
	go func() {
		for event := range clientEvents {
			eventMu.Lock()
			if event.Kind == EventTaskStarted && firstTaskID == "" {
				firstTaskID = event.TaskID
			}
			startSecond := event.Kind == EventTaskFinished && event.TaskID == firstTaskID
			eventMu.Unlock()
			if !startSecond {
				continue
			}
			go func() {
				input, _ := NewTaskInput("second task")
				_, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: input})
				secondDone <- err
			}()
			select {
			case <-provider.entered:
				close(secondStarted)
			case <-time.After(5 * time.Second):
				t.Error("second task did not reach the provider from the finish callback")
			}
		}
	}()

	firstDone := make(chan error, 1)
	input, _ := NewTaskInput("first task")
	go func() {
		_, err := client.RunTask(context.Background(), TaskRequest{SessionID: saved.ID, Input: input})
		firstDone <- err
	}()
	select {
	case <-provider.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first task did not reach the provider")
	}
	provider.release <- struct{}{}
	select {
	case err := <-firstDone:
		if err != nil {
			t.Fatalf("first task: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first task did not finish")
	}
	select {
	case <-secondStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("finish callback did not start the second task")
	}
	if state, ok := client.runningTask(saved.ID); !ok || state.Status != TaskRunning {
		t.Fatalf("second task state after first returned = %#v, ok=%t", state, ok)
	}
	if !interruptTestTask(t, client, saved.ID) {
		t.Fatal("first task cleanup removed the second task's cancellation handle")
	}
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second task error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second task did not stop after cancellation")
	}
}

type contextBlockingTool struct{ started chan struct{} }

func (tool contextBlockingTool) Definition() publictool.Definition {
	return publicmodel.FunctionTool{
		Name: "context_block", Description: "Wait until the runtime cancels the call.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (tool contextBlockingTool) Run(ctx context.Context, _ json.RawMessage) publictool.Result {
	close(tool.started)
	<-ctx.Done()
	return publictool.Result{Err: ctx.Err()}
}

func TestCancelTaskPropagatesToHostTool(t *testing.T) {
	blockingTool := contextBlockingTool{started: make(chan struct{})}
	client := newProgrammaticCore(t, &scriptedHostProvider{}, publictool.Registration{
		Tool: blockingTool,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "host", Description: "Host supplied tools."},
			PermissionClass: publictool.PermissionWorkspaceRead,
			ReadOnly:        true,
		},
	})
	if err := client.SetPermissionMode(PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	taskCtx, cancel := context.WithCancel(context.Background())
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	const executionID = "tool-execution"
	taskCtx = publictool.WithCallIdentity(taskCtx, publictool.CallIdentity{SessionID: saved.ID, TaskID: "tool-task", ExecutionID: executionID})
	client.mu.Lock()
	client.tasks.start(TaskState{Status: TaskRunning, SessionID: saved.ID, TaskID: "tool-task", ExecutionID: executionID}, cancel)
	client.mu.Unlock()
	defer func() {
		cancel()
		client.mu.Lock()
		state, _ := client.tasks.state(saved.ID)
		client.tasks.end(saved.ID, state.TaskID)
		client.mu.Unlock()
	}()
	done := make(chan internaltool.Result, 1)
	go func() {
		done <- client.registry.Run(taskCtx, "context_block", json.RawMessage(`{}`))
	}()
	select {
	case <-blockingTool.started:
	case <-time.After(5 * time.Second):
		t.Fatal("host tool did not start")
	}
	if !interruptTestTask(t, client, saved.ID) {
		t.Fatal("CancelTask returned false for the active host tool")
	}
	select {
	case result := <-done:
		if !errors.Is(result.Err, context.Canceled) {
			t.Fatalf("host tool error = %v, want context.Canceled", result.Err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host tool did not observe task cancellation")
	}
	cancel()
}

func TestCancelTaskCancelsPendingApproval(t *testing.T) {
	client := newProgrammaticCore(t, &scriptedHostProvider{})
	saved, err := client.CreateSession(context.Background(), json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	taskCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := subscribeTestEvents(t, client, saved.ID)
	const executionID = "approval-execution"
	identity := publictool.CallIdentity{SessionID: saved.ID, TaskID: "approval-task", ExecutionID: executionID, AgentID: "lead"}
	taskCtx = publictool.WithCallIdentity(taskCtx, identity)
	client.mu.Lock()
	client.tasks.start(TaskState{Status: TaskRunning, SessionID: saved.ID, TaskID: identity.TaskID, ExecutionID: executionID}, cancel)
	client.mu.Unlock()
	defer func() {
		client.mu.Lock()
		state, _ := client.tasks.state(saved.ID)
		client.tasks.end(saved.ID, state.TaskID)
		client.mu.Unlock()
	}()
	approvalDone := make(chan bool, 1)
	go func() {
		approvalDone <- (client.requestApprovalDecision(taskCtx, toolPermissionRequestForTest()) != publictool.ApprovalDeny)
	}()
	var approvalID string
	select {
	case event := <-events:
		if event.Kind != EventApprovalRequired || event.Approval == nil {
			t.Fatalf("event while awaiting approval = %#v", event)
		}
		approvalID = event.Approval.ID
	case <-time.After(5 * time.Second):
		t.Fatal("approval request was not emitted")
	}
	runtime, err := client.OpenSessionRuntime(context.Background(), saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := runtime.PendingRequests(context.Background())
	if err != nil || len(pending) != 1 || pending[0].Approval == nil || pending[0].Approval.ID != approvalID {
		t.Fatalf("pending approval snapshot = %#v, error=%v", pending, err)
	}
	if !interruptTestTask(t, client, saved.ID) {
		t.Fatal("CancelTask returned false while approval was pending")
	}
	select {
	case approved := <-approvalDone:
		if approved {
			t.Fatal("canceled approval was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("approval wait did not stop after cancellation")
	}
	select {
	case event := <-events:
		if event.Kind != EventApprovalCancelled || event.ApprovalID != approvalID {
			t.Fatalf("approval cancellation event = %#v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("approval cancellation event was not emitted")
	}
}

func sessionLockTestConfig(workspace, stateDir string) Config {
	return Config{
		Workspace: workspace, StateDir: stateDir,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": &scriptedHostProvider{}},
	}
}

func toolPermissionRequestForTest() internaltool.PermissionRequest {
	return internaltool.PermissionRequest{Tool: "test-tool"}
}

func TestSessionSubscriptionsEndOnCoreShutdown(t *testing.T) {
	ctx := t.Context()
	c, err := newTestCore(sessionLockTestConfig(t.TempDir(), t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	saved, err := c.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := c.OpenSessionRuntimeReadOnly(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := rt.SubscribeEventsWithReplayComplete(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if event := <-events; event.Kind != EventRuntimeReplayComplete {
		t.Fatal("missing replay boundary", event.Kind)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("unexpected event after shutdown")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown left a subscriber blocked")
	}
}
