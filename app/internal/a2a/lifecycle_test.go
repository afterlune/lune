package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func testServer(t *testing.T, rt *fakeRuntime) *Server {
	t.Helper()
	s := NewServer(&fakeBackend{rt: rt}, "")
	s.responseWait = time.Millisecond
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if e := s.Close(ctx); e != nil {
			t.Error(e)
		}
	})
	return s
}
func eventuallyTask(t *testing.T, s *Server, task *managedTask, state string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		task.mu.Lock()
		current := task.state
		changed := task.changed
		task.mu.Unlock()
		if current == state {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("state=%s want=%s", current, state)
		}
	}
}
func submitFake(t *testing.T, s *Server) *managedTask {
	t.Helper()
	input, _ := core.NewTaskInput("work")
	task, e := s.submitTask(context.Background(), "", input)
	if e != nil {
		t.Fatal(e)
	}
	return task
}
func TestDetachedTaskKeepsObservingCompletion(t *testing.T) {
	rt := newFakeRuntime()
	s := testServer(t, rt)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := rpcRequest{ID: 1, Params: json.RawMessage(`{"message":{"parts":[{"text":"work"}]}}`)}
	w := httptest.NewRecorder()
	s.handleSendMessage(w, ctx, req)
	cancel() // Only accepted work is required to outlive the request context.
	var response struct {
		Result struct {
			Task struct {
				ID string `json:"id"`
			} `json:"task"`
		} `json:"result"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &response); e != nil {
		t.Fatal(e)
	}
	task := s.findTask(response.Result.Task.ID)
	if task == nil {
		t.Fatal(w.Body.String())
	}
	rt.releaseCh <- core.TurnResult{Status: core.TaskCompleted, Response: json.RawMessage(`"finished"`)}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
	if s.snapshotTask(task)["artifacts"] == nil {
		t.Fatal("missing output")
	}
}
func TestReplyFailureAndStaleIDKeepPending(t *testing.T) {
	rt := newFakeRuntime(core.PendingRequest{Kind: core.PendingApproval, Approval: &core.ApprovalRequest{ID: "approve", Tool: "read_file", PathGrant: &publictool.PathGrant{Path: "/private", Access: publictool.PathRead}}})
	s := testServer(t, rt)
	task := submitFake(t, s)
	eventuallyTask(t, s, task, "TASK_STATE_INPUT_REQUIRED")
	task.mu.Lock()
	payload := task.statusData["payload"].(map[string]any)
	task.mu.Unlock()
	if payload["tool"] != "read_file" || payload["path_grant"].(*publictool.PathGrant).Path != "/private" {
		t.Fatalf("missing approval scope: %v", payload)
	}
	if e := s.resumeTaskInput(context.Background(), task, "old", "", map[string]any{"request_id": "old", "decision": "allow_session"}); e == nil {
		t.Fatal("stale input accepted")
	}
	rt.mu.Lock()
	rt.failResolve = true
	rt.mu.Unlock()
	if e := s.resumeTaskInput(context.Background(), task, "first", "", map[string]any{"request_id": "approve", "decision": "allow_session"}); e == nil {
		t.Fatal("resolve should fail")
	}
	eventuallyTask(t, s, task, "TASK_STATE_INPUT_REQUIRED")
	rt.mu.Lock()
	rt.failResolve = false
	rt.mu.Unlock()
	if e := s.resumeTaskInput(context.Background(), task, "second", "", map[string]any{"request_id": "approve", "decision": "allow_once"}); e != nil {
		t.Fatal(e)
	}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
	rt.mu.Lock()
	d := rt.decision
	rt.mu.Unlock()
	if d != publictool.ApprovalAllowOnce {
		t.Fatalf("yes gave %s", d)
	}
}
func TestInitialPartsPreservedAndContextReused(t *testing.T) {
	rt := newFakeRuntime()
	s := testServer(t, rt)
	req := rpcRequest{ID: 1, Params: json.RawMessage(`{"message":{"parts":[{"text":"first"},{"data":{"a":1}},{"text":"last"},{"data":{"b":2}}]}}`)}
	w := httptest.NewRecorder()
	s.handleSendMessage(w, context.Background(), req)
	rt.mu.Lock()
	encoded, _ := json.Marshal(rt.submitted.Input)
	rt.mu.Unlock()
	for _, want := range []string{"first", "last", `\"a\":1`, `\"b\":2`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("missing %s: %s", want, encoded)
		}
	}
	var response struct {
		Result struct {
			Task struct {
				ID string `json:"id"`
			} `json:"task"`
		} `json:"result"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &response); e != nil {
		t.Fatal(e)
	}
	task := s.findTask(response.Result.Task.ID)
	if task.contextID != "sess-a2a-1" {
		t.Fatal(task.contextID)
	}
	input, _ := core.NewTaskInput("next")
	if _, e := s.submitTask(context.Background(), task.contextID, input); !errors.Is(e, core.ErrSessionBusy) {
		t.Fatalf("concurrent context=%v", e)
	}
	rt.releaseCh <- core.TurnResult{Status: core.TaskCompleted}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
	next, e := s.submitTask(context.Background(), task.contextID, input)
	if e != nil {
		t.Fatal(e)
	}
	if next.sessionID != task.sessionID {
		t.Fatal("context changed")
	}
	if _, e = s.submitTask(context.Background(), "unknown", input); e == nil {
		t.Fatal("unknown context accepted")
	}
}
func TestRetentionOnlyEvictsTerminalTasks(t *testing.T) {
	s := NewServer(&fakeBackend{}, "")
	defer s.cancel()
	now := time.Now()
	s.now = func() time.Time { return now }
	for i := 0; i < maxRetainedTasks+2; i++ {
		id := string(rune(i + 1))
		s.tasks[id] = &managedTask{state: "TASK_STATE_COMPLETED", finishedAt: now.Add(-time.Duration(i) * time.Second)}
	}
	live := &managedTask{state: "TASK_STATE_WORKING"}
	s.tasks["live"] = live
	s.pruneLocked()
	if len(s.tasks) != maxRetainedTasks+1 || s.tasks["live"] != live {
		t.Fatal("retention limit failed")
	}
	now = now.Add(2 * time.Hour)
	s.pruneLocked()
	if len(s.tasks) != 1 {
		t.Fatal("expired tasks retained")
	}
}
func TestRecoveryKindsRemainUsable(t *testing.T) {
	for _, p := range []core.PendingRequest{
		{Kind: core.PendingModelRecoveryRequest, ModelRecovery: &core.PendingModelRecovery{CallID: "model"}},
		{Kind: core.PendingToolRecovery, ToolRecovery: &core.ToolRecoveryRequest{InvocationID: "tool"}},
	} {
		t.Run(string(p.Kind), func(t *testing.T) {
			rt := newFakeRuntime(p)
			s := testServer(t, rt)
			task := submitFake(t, s)
			eventuallyTask(t, s, task, "TASK_STATE_INPUT_REQUIRED")
			data := map[string]any{"request_id": pendingID(p), "decision": "retry", "response": map[string]any{"action": "accept"}}
			if e := s.resumeTaskInput(context.Background(), task, "message", "", data); e != nil {
				t.Fatal(e)
			}
			rt.releaseCh <- core.TurnResult{Status: core.TaskCompleted}
			eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
		})
	}
}

func TestToolRecoveryPayloadReportsWhetherRetryIsAllowed(t *testing.T) {
	for _, retryAllowed := range []bool{false, true} {
		rt := newFakeRuntime(core.PendingRequest{Kind: core.PendingToolRecovery, ToolRecovery: &core.ToolRecoveryRequest{
			InvocationID: "tool", Tool: "command", RetryAllowed: retryAllowed,
		}})
		s := testServer(t, rt)
		task := submitFake(t, s)
		eventuallyTask(t, s, task, "TASK_STATE_INPUT_REQUIRED")
		task.mu.Lock()
		payload, _ := task.statusData["payload"].(map[string]any)
		got, ok := payload["retry_allowed"].(bool)
		task.mu.Unlock()
		if !ok || got != retryAllowed {
			t.Fatalf("retry_allowed = %v, ok=%t; want %t", got, ok, retryAllowed)
		}
	}
}
func TestCompletionCannotBeOverwrittenByCancellation(t *testing.T) {
	rt := newFakeRuntime()
	s := testServer(t, rt)
	task := submitFake(t, s)
	rt.releaseCh <- core.TurnResult{Status: core.TaskCompleted}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
	if e := s.cancelTask(context.Background(), task); e != nil {
		t.Fatal(e)
	}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
}

func TestToolRecoveryRetriesAdvanceWithoutRepeatingDecision(t *testing.T) {
	rt := newFakeRuntime(core.PendingRequest{Kind: core.PendingToolRecovery, ToolRecovery: &core.ToolRecoveryRequest{InvocationID: "tool"}})
	rt.recoverFailures = 1
	s := testServer(t, rt)
	task := submitFake(t, s)
	eventuallyTask(t, s, task, "TASK_STATE_INPUT_REQUIRED")
	if e := s.resumeTaskInput(context.Background(), task, "retry", "", map[string]any{"request_id": "tool", "decision": "retry"}); e == nil {
		t.Fatal("expected recover failure")
	}
	task.opMu.Lock()
	finished := s.refreshTask(task)
	task.opMu.Unlock()
	if finished {
		t.Fatal("failed Recover lost the interaction")
	}
	if e := s.resumeTaskInput(context.Background(), task, "retry", "", map[string]any{"request_id": "tool", "decision": "retry"}); e != nil {
		t.Fatal(e)
	}
	rt.releaseCh <- core.TurnResult{Status: core.TaskCompleted}
	eventuallyTask(t, s, task, "TASK_STATE_COMPLETED")
	rt.mu.Lock()
	resolves := rt.toolResolves
	closes := rt.closeCount
	rt.mu.Unlock()
	if resolves != 1 || closes != 1 {
		t.Fatalf("resolves=%d closes=%d", resolves, closes)
	}
}

func TestObserveUsesExecutionReceipt(t *testing.T) {
	for status, want := range map[core.TaskStatus]string{core.TaskCompleted: "TASK_STATE_COMPLETED", core.TaskCancelled: "TASK_STATE_CANCELED", core.TaskDiscarded: "TASK_STATE_CANCELED", core.TaskFailed: "TASK_STATE_FAILED"} {
		t.Run(string(status), func(t *testing.T) {
			rt := newFakeRuntime()
			s := testServer(t, rt)
			task := submitFake(t, s)
			rt.releaseCh <- core.TurnResult{ExecutionID: "exec-1", Status: status}
			eventuallyTask(t, s, task, want)
		})
	}
}

func TestRepliesStayBoundToTheirWait(t *testing.T) {
	s := NewServer(&fakeBackend{}, "")
	defer s.cancel()
	defer s.stopAdmission()
	s.responseWait = time.Millisecond
	rt := newFakeRuntime()
	task := &managedTask{id: "fixture", sessionID: "s", state: "TASK_STATE_WORKING", runtime: rt, changed: make(chan struct{})}
	s.tasks[task.id] = task
	reply := func(message, request, choice string) bool {
		parts := []map[string]any{{"text": choice}}
		if request != "" {
			parts = []map[string]any{{"data": map[string]any{"request_id": request, "decision": choice}}}
		}
		raw, _ := json.Marshal(map[string]any{"message": map[string]any{"taskId": task.id, "messageId": message, "parts": parts}})
		w := httptest.NewRecorder()
		s.handleSendMessage(w, t.Context(), rpcRequest{ID: 1, Params: raw})
		var r struct {
			Error json.RawMessage `json:"error"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &r); e != nil {
			t.Fatal(e)
		}
		select {
		case <-rt.releaseCh:
		default:
		}
		return r.Error == nil
	}
	park := func(id string) {
		if err := s.parkTask(task, core.PendingRequest{Kind: core.PendingApproval, Approval: &core.ApprovalRequest{ID: id, Tool: "fixture"}}); err != nil {
			t.Fatal(err)
		}
	}
	park("first")
	if reply("a", "first", "bad-decision") || len(task.replies) != 0 {
		t.Fatal("malformed answer consumed its message ID")
	}
	if reply("a", "", "deny") || reply("", "first", "deny") {
		t.Fatal("unbound reply accepted")
	}
	if !reply("a", "first", "deny") {
		t.Fatal("decision rejected")
	}
	park("second")
	if !reply("a", "first", "deny") || rt.resolvedID != "first" {
		t.Fatal("lost acknowledgement or redirected replay")
	}
	if reply("a", "second", "deny") || reply("b", "first", "deny") || reply("a", "first", "allow_once") {
		t.Fatal("conflicting/stale reply accepted")
	}
	if !reply("b", "second", "deny") || rt.resolvedID != "second" {
		t.Fatal("second wait lost")
	}
}
