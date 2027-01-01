package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type treeProvider struct {
	mu                   sync.Mutex
	requests             []string
	parallel             chan struct{}
	arrived              int
	hold, ready, stopped chan struct{}
}

func (*treeProvider) Name() string { return "stub" }
func (p *treeProvider) CreateResponse(ctx context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	raw, _ := json.Marshal(req.Input)
	input := string(raw)
	p.mu.Lock()
	p.requests = append(p.requests, input)
	p.mu.Unlock()
	var calls []model.ResponseOutputItem
	call := func(task, access string) {
		calls = append(calls, model.OutputFunctionCall{CallID: task, Name: subagent.ToolName, Arguments: fmt.Sprintf(`{"task":%q,"access":%q}`, task, access)})
	}
	switch {
	case strings.Contains(input, "function_call_output"):
		if p.parallel == nil && strings.Contains(input, "root-work") && !strings.Contains(input, "excess-work") {
			call("excess-work", "read")
		}
	case strings.Contains(input, "fork-work"):
		calls = append(calls, model.OutputFunctionCall{CallID: "fork", Name: subagent.ToolName, Arguments: `{"task":"inspect","mode":"fork"}`})
		call("write-request", "write")
	case strings.Contains(input, "root-work"):
		call("child-work", "read")
		if p.parallel != nil {
			call("sibling-work", "read")
		}
	case p.parallel != nil:
		p.mu.Lock()
		p.arrived++
		if p.arrived == 2 {
			close(p.parallel)
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.parallel:
		}
		if p.hold != nil {
			p.ready <- struct{}{}
			select {
			case <-ctx.Done():
				p.stopped <- struct{}{}
				return nil, ctx.Err()
			case <-p.hold:
			}
		}
	case strings.Contains(input, `"child-work"`):
		call("unsafe-work", "write")
		call("grandchild-work", "read")
	case strings.Contains(input, "grandchild-work"):
		call("too-deep-work", "read")
	}
	if len(calls) == 0 {
		calls = append(calls, model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "worker-done"}}})
	}
	return &model.ModelResponse{Status: "completed", Usage: model.ResponseUsage{InputTokens: 2, OutputTokens: 1, TotalTokens: 3}, Output: calls}, nil
}

func (p *treeProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	res, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: res})
	}
	return res, err
}

func TestSubagentTree(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			project, _ := testProjectWithProvider()
			project.Runtime.MaxParallelAgents = n
			provider := &treeProvider{}
			if n == 2 {
				provider.parallel = make(chan struct{})
			}
			rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider}}, SubagentOptions: &subagent.Config{MaxChildrenPerAgent: n, MaxDepth: 2}})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close(context.Background())
			sess, err := rt.CreateSession(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			input, _ := core.NewTaskInput("root-work")
			res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input})
			provider.mu.Lock()
			defer provider.mu.Unlock()
			trace := strings.Join(provider.requests, "\n")
			if err != nil || res.Status != core.TaskCompleted {
				t.Fatalf("result %+v err %v trace %s", res, err, trace)
			}
			saved, err := rt.GetSession(ctx, sess.ID)
			if err != nil || len(saved.UsageRequests) != len(provider.requests) || len(saved.AgentUsage) != 3 {
				t.Fatalf("usage %d/%d agents %v err %v", len(saved.UsageRequests), len(provider.requests), saved.AgentUsage, err)
			}
			for _, record := range saved.UsageRequests {
				if record.ExecutionID != res.ExecutionID {
					t.Fatalf("foreign usage %+v", record)
				}
			}
			// This fixture uses direct commands, which cannot enforce a read-only child.
			parent, child := provider.requests[0], provider.requests[1]
			if !strings.Contains(parent, "Shell: ") || !strings.Contains(child, "Execution permissions: read-only") ||
				!strings.Contains(child, "Host platform: ") || strings.Contains(child, "Shell: ") || strings.Contains(child, "PATH match") {
				t.Fatal("environment did not follow subagent command visibility")
			}
			want := []string{"worker-done"}
			if n == 1 {
				want = append(want, "depth limit", "child limit", "parent permission")
			}
			for _, term := range want {
				if !strings.Contains(trace, term) {
					t.Fatalf("missing %s in %s", term, trace)
				}
			}
		})
	}
}

func TestSubagentForkAndTurnPermissionLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	project, _ := testProjectWithProvider()
	provider := &treeProvider{}
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider}}, SubagentOptions: &subagent.Config{}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	if err := rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
		t.Fatal(err)
	}
	sess, err := rt.CreateSession(ctx, json.RawMessage(`[{"role":"user","type":"message","content":"committed-history"}]`))
	if err != nil {
		t.Fatal(err)
	}
	input, _ := core.NewTaskInput("fork-work")
	res, err := rt.RunTask(ctx, core.TaskRequest{SessionID: sess.ID, Input: input, PermissionLimit: core.PermissionReadOnly})
	if err != nil || res.Status != core.TaskCompleted {
		t.Fatalf("%+v %v", res, err)
	}
	sessions, err := rt.ListSessions(ctx, 100, true)
	if err != nil || len(sessions) != 1 || sessions[0].ID != sess.ID {
		t.Fatalf("child cleanup failed: %d sessions, %v", len(sessions), err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 3 || !strings.Contains(provider.requests[1], "committed-history") || strings.Contains(provider.requests[1], "fork-work") || !strings.Contains(provider.requests[2], "parent permission") || !strings.Contains(provider.requests[2], "worker-done") {
		t.Fatalf("unexpected delegation trace %v", provider.requests)
	}
}

func TestDelegationConsent(t *testing.T) {
	for _, mode := range []string{"task", "fork"} {
		for _, decision := range []tool.ApprovalDecision{tool.ApprovalAllowOnce, tool.ApprovalDeny} {
			t.Run(mode+string(decision), func(t *testing.T) {
				ctx := t.Context()
				project, _ := testProjectWithProvider()
				project.Models.Providers["remote"] = model.ProviderConfig{Protocol: "responses"}
				project.Models.Profiles["other"] = model.ModelProfile{Provider: "remote", Model: "remote"}
				parent := &planRuntimeProvider{responses: []*model.ModelResponse{{Status: "completed", Output: []model.ResponseOutputItem{model.OutputFunctionCall{CallID: "call", Name: "subagent", Arguments: fmt.Sprintf(`{"task":"inspect","model":"other","mode":%q}`, mode)}}}, completedText("done")}}
				child := &planRuntimeProvider{responses: []*model.ModelResponse{completedText("child")}}
				rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": parent, "remote": remoteProvider{child}}}, SubagentOptions: &subagent.Config{}})
				if err != nil {
					t.Fatal(err)
				}
				defer rt.Close(context.Background())
				if err = rt.SetPermissionMode(core.PermissionFullAccess); err != nil {
					t.Fatal(err)
				}
				sess, err := rt.CreateSession(ctx, json.RawMessage(`[{"role":"user","type":"message","content":"committed-history"}]`))
				if err != nil {
					t.Fatal(err)
				}
				input, _ := core.NewTaskInput("delegate")
				runtime, err := rt.OpenSessionRuntime(ctx, sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer runtime.Close(context.Background())
				ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				sub, err := runtime.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle)
				if err != nil {
					t.Fatal(err)
				}
				pending, err := runtime.PendingRequests(ctx)
				for len(pending) == 0 && err == nil && ctx.Err() == nil {
					time.Sleep(time.Millisecond)
					pending, err = runtime.PendingRequests(ctx)
				}
				if len(child.requests) != 0 {
					t.Fatal("child invoked before confirmation")
				}
				if err != nil || len(pending) != 1 || pending[0].Approval == nil {
					t.Fatal(pending, err)
				}
				a := pending[0].Approval
				if !a.RequireExplicitConfirmation || !strings.Contains(a.Reason, "remote") || strings.Contains(a.Reason, "history") != (mode == "fork") {
					t.Fatal(a.Reason)
				}
				if err = runtime.ResolveApprovalDecision(ctx, a.ID, tool.ApprovalAllowSession); err == nil {
					t.Fatal("session authorization accepted")
				}
				if err = runtime.ResolveApprovalDecision(ctx, a.ID, decision); err != nil {
					t.Fatal(err)
				}
				res, err := runtime.WaitTurn(ctx, sub.ExecutionID)
				if err != nil || res.Status != core.TaskCompleted || (len(child.requests) == 1) != (decision == tool.ApprovalAllowOnce) {
					t.Fatal(res.Status, err, len(child.requests))
				}
			})
		}
	}
}

type remoteProvider struct{ *planRuntimeProvider }

func (remoteProvider) Name() string { return "remote" }

func TestInterruptOneManagedChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	project, _ := testProjectWithProvider()
	project.Runtime.MaxParallelAgents = 2
	provider := &treeProvider{parallel: make(chan struct{}), ready: make(chan struct{}, 2), hold: make(chan struct{}), stopped: make(chan struct{}, 2)}
	release := sync.OnceFunc(func() { close(provider.hold) })
	rt, err := New(Config{Config: core.Config{Workspace: t.TempDir(), StateDir: t.TempDir(), ProjectConfig: &project, ModelProviders: map[string]model.Provider{"stub": provider}}, SubagentOptions: &subagent.Config{MaxChildrenPerAgent: 2, MaxDepth: 2}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	defer release()
	sess, err := rt.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, err := rt.OpenSessionRuntime(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close(context.Background())
	input, _ := core.NewTaskInput("root-work")
	admission, err := root.SubmitTurn(ctx, core.TurnRequest{Input: input}, core.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-provider.ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	events, err := rt.RuntimeEventsAfter(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range events {
		var e core.Event
		if json.Unmarshal(row.Payload, &e) == nil && e.Kind == core.EventAgentStarted && e.ExecutionID == admission.ExecutionID {
			ids = append(ids, e.AgentID)
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatal("expected two distinct delegates", ids)
	}
	if ok, _ := root.InterruptAgent(ctx, "previous", ids[0]); ok {
		t.Fatal("stale identity accepted")
	}
	if ok, e := root.InterruptAgent(ctx, admission.ExecutionID, ids[0]); e != nil || !ok {
		t.Fatal("child stop rejected", e)
	}
	select {
	case <-provider.stopped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release()
	result, err := root.WaitTurn(ctx, admission.ExecutionID)
	if err != nil || result.Status != core.TaskCompleted {
		t.Fatalf("parent completion: %v %v", result.Status, err)
	}
	events, err = rt.RuntimeEventsAfter(ctx, sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]core.TaskStatus{}
	for _, row := range events {
		var e core.Event
		if json.Unmarshal(row.Payload, &e) == nil && e.Kind == core.EventAgentFinished && e.Team != nil {
			statuses[e.AgentID] = e.Status
		}
	}
	if statuses[ids[0]] != core.TaskCancelled || statuses[ids[1]] != core.TaskCompleted {
		t.Fatal(statuses)
	}
}
