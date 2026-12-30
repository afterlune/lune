package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/taskdiff"
)

type receiptFailureStore struct {
	storage.SessionStore
	failed atomic.Bool
	suffix string
}

func (s *receiptFailureStore) Create(ctx context.Context, snap storage.Snapshot) error {
	var data struct{ Delegation *struct{ SessionID string } }
	if err := json.Unmarshal(snap.Data, &data); err != nil {
		return err
	}
	if data.Delegation != nil && (s.suffix == "reserved" || s.suffix == "created") && s.failed.CompareAndSwap(false, true) {
		if s.suffix == "created" {
			if err := s.SessionStore.Create(ctx, snap); err != nil {
				return err
			}
		}
		return errors.New("child creation interrupted")
	}
	return s.SessionStore.Create(ctx, snap)
}

func (s *receiptFailureStore) SaveToolInvocationOutput(c context.Context, r, i, status string, out json.RawMessage, write *taskdiff.Write, event json.RawMessage) error {
	if strings.HasSuffix(i, s.suffix) && s.failed.CompareAndSwap(false, true) {
		return errors.New("simulated receipt write failure")
	}
	return s.SessionStore.SaveToolInvocationOutput(c, r, i, status, out, write, event)
}

type countingWriteTool struct {
	calls   atomic.Int32
	started chan struct{}
}

func (t *countingWriteTool) Definition() model.FunctionTool {
	return model.FunctionTool{Name: "review_tool", Description: "Test", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}
}

func (t *countingWriteTool) Run(ctx context.Context, args json.RawMessage) tool.Result {
	if t.calls.Add(1) == 1 && t.started != nil {
		close(t.started)
		<-ctx.Done()
		return tool.Result{Err: ctx.Err()}
	}
	return tool.Result{Output: "ok"}
}

func TestSubagentReceipts(t *testing.T) {
	for _, scenario := range []string{"inner", "outer", "discard", "shutdown", "cancel", "nested", "reserved", "created"} {
		t.Run(scenario, func(t *testing.T) { testSubagentReceipts(t, scenario) })
	}
}

func testSubagentReceipts(t *testing.T, scenario string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	project, _ := testProjectWithProvider()
	call := func(id, name, args string) *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: id, Name: name, Arguments: args}}}
	}
	delegate := call("outer", "subagent", `{"task":"do work","access":"write"}`)
	p := &planRuntimeProvider{responses: []*model.ModelResponse{
		delegate, call("inner", "review_tool", "{}"), completedText("child done"), completedText("parent done"),
	}}
	if scenario == "nested" {
		p.responses = []*model.ModelResponse{delegate, call("middle", "subagent", `{"task":"nested work","access":"write"}`),
			call("inner", "review_tool", "{}"), completedText("nested done"), completedText("child done"), completedText("parent done")}
	}
	store := &receiptFailureStore{SessionStore: memory.NewSessionStore(), suffix: ":inner"}
	if scenario == "outer" {
		store.suffix = ":outer"
	}
	creating := scenario == "reserved" || scenario == "created"
	if creating {
		store.suffix = scenario
	}
	w := &countingWriteTool{}
	cfg := Config{
		Config: core.Config{
			Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, SessionStore: store,
			Tools: []tool.Registration{{Tool: w, Metadata: tool.Metadata{
				Category: tool.Category{Name: "test", Description: "test"}, PermissionClass: tool.PermissionWorkspaceWrite, AlwaysVisible: true,
			}}},
			ModelProviders: map[string]model.Provider{"stub": p},
		},
		SubagentOptions: &subagent.Config{MaxDepth: 2},
	}
	if scenario == "shutdown" || scenario == "cancel" {
		w.started = make(chan struct{})
	}
	rt, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if rt != nil {
			rt.Close(context.Background())
		}
	}()
	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("parent")
	var result core.TaskResult
	if w.started != nil {
		parent, err := rt.OpenSessionRuntime(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		sub, err := parent.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-w.started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if scenario == "cancel" {
			defer parent.Close(context.Background())
			if ok, err := parent.Interrupt(ctx, sub.ExecutionID); !ok || err != nil {
				t.Fatalf("interrupt %v %v", ok, err)
			}
			if res, err := parent.WaitTurn(ctx, sub.ExecutionID); err != nil || res.Status != core.TaskCancelled {
				t.Fatalf("cancel %+v err %v", res, err)
			}
			if _, ok, err := store.GetDocument(ctx, sess.ID, "core.children", "active"); err != nil || ok {
				t.Fatalf("child link retained: %v", err)
			}
			return
		}
		if err := parent.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if err := rt.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	} else {
		result, err = rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
		wantErr := core.ErrTaskPaused
		if scenario == "outer" {
			wantErr = core.ErrToolInvocationPersistence
		}
		var expected int32 = 1
		if creating {
			expected = 0
		}
		if !errors.Is(err, wantErr) || result.Status != core.TaskPaused || !store.failed.Load() || w.calls.Load() != expected {
			t.Fatalf("parent %v err %v writes %d", result.Status, err, w.calls.Load())
		}
		if err := rt.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rt, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ForkSession(ctx, sess.ID); err == nil {
		t.Fatal("forked unresolved delegation")
	}
	parent, err := rt.OpenSessionRuntime(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close(context.Background())
	listed, err := rt.ListSessions(ctx, 100, true)
	if err != nil || len(listed) != 1 || listed[0].ID != sess.ID {
		t.Fatalf("unexpected sessions %d err %v", len(listed), err)
	}
	doc, ok, err := store.GetDocument(ctx, sess.ID, "core.children", "active")
	var links map[string]struct{ SessionID string }
	if err != nil || !ok || json.Unmarshal(doc.Data, &links) != nil || len(links) != 1 {
		t.Fatalf("child link missing: %v", err)
	}
	workspace := rt.Workspace()
	for _, link := range links {
		if creating {
			_, err := store.Get(ctx, link.SessionID, workspace)
			if scenario == "reserved" && !errors.Is(err, storage.ErrNotFound) || scenario == "created" && err != nil {
				t.Fatal("wrong child creation boundary", err)
			}
		}
		if _, err := rt.OpenSessionRuntime(ctx, link.SessionID); err == nil {
			t.Fatal("opened managed child independently")
		}
		t.Cleanup(func() {
			if _, err := store.Get(context.Background(), link.SessionID, workspace); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("child not removed: %v", err)
			}
		})
	}
	if scenario == "discard" {
		if ok, err := parent.DiscardPaused(ctx); err != nil || !ok {
			t.Fatalf("discard %v: %v", ok, err)
		}
		return
	}
	requests, err := parent.PendingRequests(ctx)
	if scenario == "outer" || creating {
		if err != nil || len(requests) != 0 {
			t.Fatalf("unexpected recovery %v: %v", requests, err)
		}
	} else {
		if err != nil || len(requests) != 1 || requests[0].ToolRecovery == nil {
			t.Fatalf("requests %+v err %v", requests, err)
		}
		rec := requests[0].ToolRecovery
		if scenario == "inner" {
			blocked, err := rt.ResumeTask(ctx, sess.ID)
			var required *core.ToolRecoveryRequiredError
			if blocked.Status != core.TaskPaused || !errors.As(err, &required) || required.InvocationID != rec.InvocationID || w.calls.Load() != 1 {
				t.Fatalf("unresolved child resumed: %v %v", blocked.Status, err)
			}
		}
		if rec.Tool != "review_tool" || rec.RetryAllowed || !strings.HasPrefix(rec.AgentID, "lead/") {
			t.Fatalf("recovery %+v", rec)
		}
		if err := parent.ResolveToolRecovery(ctx, rec.InvocationID, core.ToolRecoveryResolution{Decision: core.ToolRecoveryRetry}); err == nil {
			t.Fatal("retry allowed for write")
		}
		if err := parent.ResolveToolRecovery(ctx, rec.InvocationID, core.ToolRecoveryResolution{Decision: core.ToolRecoveryResolve, Output: "  "}); err == nil {
			t.Fatal("empty result accepted")
		}
		choice := core.ToolRecoveryResolution{Decision: core.ToolRecoveryResolve, Output: "verified child write"}
		if err := parent.ResolveToolRecovery(ctx, rec.InvocationID, choice); err != nil {
			t.Fatal(err)
		}
		if err := parent.ResolveToolRecovery(ctx, rec.InvocationID, choice); err == nil {
			t.Fatal("duplicate result accepted")
		}

	}
	result, err = rt.ResumeTask(ctx, sess.ID)
	if err != nil || result.Status != core.TaskCompleted || w.calls.Load() != 1 || !strings.Contains(string(result.Response), "parent done") {
		t.Fatalf("parent %v err %v writes %d", result.Status, err, w.calls.Load())
	}
	sessions, err := rt.ListSessions(ctx, 100, true)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("remaining sessions %d err %v", len(sessions), err)
	}
}

func TestSubagentBudget(t *testing.T) {
	project, _ := testProjectWithProvider()
	parent := func() *model.ModelResponse {
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "outer", Name: "subagent", Arguments: `{"task":"child"}`}}}
	}
	p := &planRuntimeProvider{responses: []*model.ModelResponse{parent(), completedText("child done"), completedText("parent done")}}
	p.responses[1].Usage = model.ResponseUsage{InputTokens: 5, OutputTokens: 5, TotalTokens: 10}
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": p}}, SubagentOptions: &subagent.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	sess, err := rt.CreateSession(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("delegate")
	res, err := rt.RunTask(t.Context(), core.TaskRequest{SessionID: sess.ID, Input: input, Execution: core.ExecutionOptions{TokenBudget: 100000}})
	if !errors.Is(err, core.ErrTaskPaused) || res.BudgetReason != core.BudgetMaxTokens || len(p.snapshotRequests()) != 1 {
		t.Fatalf("parent %+v err %v requests %d", res, err, len(p.snapshotRequests()))
	}
	res, err = rt.ResumeTask(t.Context(), sess.ID, core.ExecutionOptions{TokenBudget: 200000})
	if err != nil || res.Status != core.TaskCompleted || !strings.Contains(string(res.Response), "parent done") {
		t.Fatalf("resume %+v err %v", res, err)
	}
	saved, err := rt.GetSession(t.Context(), sess.ID)
	if err != nil || len(saved.UsageRequests) != 3 {
		t.Fatalf("usage records %d err %v", len(saved.UsageRequests), err)
	}
}
