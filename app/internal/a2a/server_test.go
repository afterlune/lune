package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	core "github.com/afterlune/lune/app/internal/host"
)

type fakeRuntime struct {
	mu              sync.Mutex
	pending         []core.PendingRequest
	resolvedID      string
	approved        bool
	waitID          string
	waitResult      *core.ExternalWaitResult
	interrupted     string
	releaseCh       chan core.TurnResult
	result          *core.TurnResult
	failResolve     bool
	recoverFailures int
	toolResolves    int
	submitted       core.TurnRequest
	decision        publictool.ApprovalDecision
	closeCount      int
	closeErr        error
}

func newFakeRuntime(initialPending ...core.PendingRequest) *fakeRuntime {
	return &fakeRuntime{
		pending:   append([]core.PendingRequest(nil), initialPending...),
		releaseCh: make(chan core.TurnResult, 1),
	}
}

func (f *fakeRuntime) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCount++
	return f.closeErr
}

func (f *fakeRuntime) SubmitTurn(_ context.Context, request core.TurnRequest, _ core.SubmissionMode) (core.TurnSubmission, error) {
	f.mu.Lock()
	f.submitted = request
	f.result = nil
	f.mu.Unlock()
	return core.TurnSubmission{ExecutionID: "exec-1"}, nil
}

func (f *fakeRuntime) State(context.Context) (core.RuntimeState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.result != nil && f.result.Status != core.TaskPaused {
		return core.RuntimeState{Task: core.TaskState{Status: core.TaskIdle}}, nil
	}
	status := core.TaskRunning
	if f.result != nil {
		status = f.result.Status
	}
	return core.RuntimeState{Task: core.TaskState{Status: status, ExecutionID: "exec-1"}}, nil
}
func (f *fakeRuntime) GetTurnResult(_ context.Context, id string) (core.TurnResult, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case r := <-f.releaseCh:
		f.result = &r
	default:
	}
	if f.result != nil && id == "exec-1" {
		return *f.result, true, nil
	}
	return core.TurnResult{}, false, nil
}
func (f *fakeRuntime) Recover(_ context.Context, executionID, modelRequestID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recoverFailures > 0 {
		f.recoverFailures--
		return fmt.Errorf("retry temporarily unavailable")
	}
	if executionID != "exec-1" {
		return fmt.Errorf("wrong execution")
	}
	if modelRequestID != "" && (len(f.pending) == 0 || pendingID(f.pending[0]) != modelRequestID) {
		return fmt.Errorf("wrong model retry")
	}
	f.pending = nil
	f.result = nil
	return nil
}
func (f *fakeRuntime) DiscardPaused(context.Context) (bool, error) { return false, nil }
func (f *fakeRuntime) ResolveToolRecovery(context.Context, string, core.ToolRecoveryResolution) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toolResolves++
	f.pending = nil
	return nil
}
func (f *fakeRuntime) ResolveApprovalDecision(_ context.Context, id string, d publictool.ApprovalDecision) error {
	f.mu.Lock()
	f.decision = d
	fail := f.failResolve
	f.mu.Unlock()
	if fail {
		return fmt.Errorf("resolve failed")
	}
	return f.ResolveApproval(id, d != publictool.ApprovalDeny)
}

func (f *fakeRuntime) PendingRequests(_ context.Context) ([]core.PendingRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]core.PendingRequest(nil), f.pending...), nil
}

func (f *fakeRuntime) ResolveApproval(id string, allowed bool) error {
	f.mu.Lock()
	f.resolvedID = id
	f.approved = allowed
	f.pending = nil
	f.mu.Unlock()
	if allowed {
		f.releaseCh <- core.TurnResult{
			ExecutionID: "exec-1",
			Status:      core.TaskCompleted,
			Response:    json.RawMessage(`"approval granted and command executed"`),
		}
	} else {
		f.releaseCh <- core.TurnResult{
			ExecutionID: "exec-1",
			Status:      core.TaskCancelled,
		}
	}
	return nil
}

func (f *fakeRuntime) CompleteExternalWait(_ context.Context, waitID string, result core.ExternalWaitResult) error {
	f.mu.Lock()
	f.waitID = waitID
	f.waitResult = &result
	f.pending = nil
	f.mu.Unlock()
	f.releaseCh <- core.TurnResult{
		ExecutionID: "exec-1",
		Status:      core.TaskCompleted,
		Response:    json.RawMessage(`"question answered"`),
	}
	return nil
}

func (f *fakeRuntime) Interrupt(_ context.Context, executionID string) (bool, error) {
	f.mu.Lock()
	f.interrupted = executionID
	f.pending = nil
	f.mu.Unlock()
	select {
	case f.releaseCh <- core.TurnResult{ExecutionID: executionID, Status: core.TaskCancelled}:
	default:
	}
	return true, nil
}

type fakeBackend struct {
	rt *fakeRuntime
}

func (b *fakeBackend) GetSession(_ context.Context, id string) (core.Session, error) {
	if id != "sess-a2a-1" {
		return core.Session{}, fmt.Errorf("unknown context")
	}
	return core.Session{ID: id}, nil
}

func (b *fakeBackend) CreateSession(_ context.Context, _ json.RawMessage) (core.Session, error) {
	return core.Session{ID: "sess-a2a-1"}, nil
}

func (b *fakeBackend) OpenSessionRuntime(_ context.Context, _ string) (SessionRuntime, error) {
	return b.rt, nil
}

func postRPC(t *testing.T, srv http.Handler, token, method string, params any) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec.Code, decoded
}

func TestAgentCardAndAuthBoundary(t *testing.T) {
	rt := newFakeRuntime()
	srv := NewServer(&fakeBackend{rt: rt}, "secret-token")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := srv.Close(ctx); err != nil {
			t.Error(err)
		}
	})

	cardReq := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	cardRec := httptest.NewRecorder()
	srv.ServeHTTP(cardRec, cardReq)
	if cardRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", cardRec.Code)
	}
	var card map[string]any
	if err := json.Unmarshal(cardRec.Body.Bytes(), &card); err != nil {
		t.Fatalf("decode card: %v", err)
	}
	if card["protocolVersion"] != "1.0" {
		t.Fatalf("expected protocolVersion 1.0, got %v", card["protocolVersion"])
	}

	code, _ := postRPC(t, srv, "wrong-token", "SendMessage", map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthorized, got %d", code)
	}
}

func TestSendMessageApprovalInputRequiredToCompleted(t *testing.T) {
	rt := newFakeRuntime(core.PendingRequest{
		Kind: core.PendingApproval,
		Approval: &core.ApprovalRequest{
			ID:   "apr-42",
			Tool: "command",
		},
	})
	srv := NewServer(&fakeBackend{rt: rt}, "token-ok")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := srv.Close(ctx); err != nil {
			t.Error(err)
		}
	})

	code, resp := postRPC(t, srv, "token-ok", "SendMessage", map[string]any{
		"message": map[string]any{
			"parts": []map[string]any{{"text": "run tests"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	result := resp["result"].(map[string]any)
	task := result["task"].(map[string]any)
	taskID := task["id"].(string)
	status := task["status"].(map[string]any)
	if status["state"] != "TASK_STATE_INPUT_REQUIRED" {
		t.Fatalf("expected TASK_STATE_INPUT_REQUIRED, got %v", status["state"])
	}

	code, resp2 := postRPC(t, srv, "token-ok", "SendMessage", map[string]any{
		"message": map[string]any{
			"taskId":    taskID,
			"messageId": "approve-42", "parts": []map[string]any{{"data": map[string]string{"decision": "allow_once", "request_id": "apr-42"}}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("expected 200 on approval reply, got %d", code)
	}
	task2 := resp2["result"].(map[string]any)["task"].(map[string]any)
	status2 := task2["status"].(map[string]any)
	if status2["state"] != "TASK_STATE_COMPLETED" {
		t.Fatalf("expected TASK_STATE_COMPLETED, got %v", status2["state"])
	}
	if !rt.approved || rt.resolvedID != "apr-42" {
		t.Fatalf("expected approval apr-42 to be approved")
	}
}

func TestCancelTaskInterruptsRuntime(t *testing.T) {
	rt := newFakeRuntime(core.PendingRequest{
		Kind: core.PendingApproval,
		Approval: &core.ApprovalRequest{
			ID:   "apr-cancel",
			Tool: "command",
		},
	})
	srv := NewServer(&fakeBackend{rt: rt}, "")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := srv.Close(ctx); err != nil {
			t.Error(err)
		}
	})

	_, resp := postRPC(t, srv, "", "SendMessage", map[string]any{
		"message": map[string]any{
			"parts": []map[string]any{{"text": "long running build"}},
		},
	})
	taskID := resp["result"].(map[string]any)["task"].(map[string]any)["id"].(string)

	_, cancelResp := postRPC(t, srv, "", "CancelTask", map[string]any{"id": taskID})
	canceledTask := cancelResp["result"].(map[string]any)
	status := canceledTask["status"].(map[string]any)
	if status["state"] != "TASK_STATE_CANCELED" {
		t.Fatalf("expected TASK_STATE_CANCELED, got %v", status["state"])
	}
	if rt.interrupted != "exec-1" {
		t.Fatalf("expected Interrupt(exec-1), got %q", rt.interrupted)
	}
}

func TestFinalizationRetainsOwnershipUntilRuntimeCloses(t *testing.T) {
	rt := newFakeRuntime()
	rt.closeErr = fmt.Errorf("storage busy")
	server := NewServer(&fakeBackend{}, "")
	defer server.cancel()
	task := &managedTask{id: "task", sessionID: "session", state: "TASK_STATE_WORKING", runtime: rt, changed: make(chan struct{})}
	if server.finishTask(task, "TASK_STATE_COMPLETED", "", nil, "done") {
		t.Fatal("finalized despite close failure")
	}
	if terminal(task.state) || !task.finishedAt.IsZero() {
		t.Fatal("released task ownership before cleanup")
	}
	rt.closeErr = nil
	if !server.finishTask(task, "TASK_STATE_COMPLETED", "", nil, "done") || !terminal(task.state) || rt.closeCount != 2 {
		t.Fatalf("retry failed: task=%+v closes=%d", task, rt.closeCount)
	}
}
