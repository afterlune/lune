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

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/session"
	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type argEchoTool struct {
	name            string
	permissionClass publictool.PermissionClass
	alwaysVisible   bool
	calls           atomic.Int32
	mu              sync.Mutex
	seenArgs        []string
}

func (t *argEchoTool) Definition() publictool.Definition {
	return publictool.Definition{
		Name:        t.name,
		Description: "Echo test tool",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"},"block":{"type":"boolean"},"escalate":{"type":"boolean"},"relaxed":{"type":"boolean"}}}`),
	}
}

func (t *argEchoTool) Run(_ context.Context, args json.RawMessage) publictool.Result {
	t.calls.Add(1)
	t.mu.Lock()
	t.seenArgs = append(t.seenArgs, string(args))
	t.mu.Unlock()
	var payload struct {
		Msg string `json:"msg"`
	}
	_ = json.Unmarshal(args, &payload)
	if payload.Msg == "" {
		payload.Msg = "ok"
	}
	return publictool.Result{Output: payload.Msg}
}

func (t *argEchoTool) registration() publictool.Registration {
	return publictool.Registration{
		Tool: t,
		Metadata: publictool.Metadata{
			Category:        publictool.Category{Name: "ext", Description: "Extension test tools"},
			PermissionClass: t.permissionClass,
			AlwaysVisible:   t.alwaysVisible,
		},
	}
}

type customTestPermissionPolicy struct {
	mu          sync.Mutex
	evaluations []publictool.PermissionEvaluation
}

func (p *customTestPermissionPolicy) ToolVisible(_ context.Context, name string, _ publictool.Metadata, _ string, defaultVisible bool) bool {
	if name == "hidden_tool" {
		return false
	}
	return defaultVisible
}

func (p *customTestPermissionPolicy) Authorize(_ context.Context, eval publictool.PermissionEvaluation) (publictool.PermissionVerdict, error) {
	p.mu.Lock()
	p.evaluations = append(p.evaluations, eval)
	p.mu.Unlock()

	var args struct {
		Block    bool `json:"block"`
		Escalate bool `json:"escalate"`
		Relaxed  bool `json:"relaxed"`
	}
	_ = json.Unmarshal(eval.Arguments, &args)

	if eval.Tool == "safe_tool" && args.Block {
		return publictool.PermissionVerdict{
			Decision: publictool.PermissionDeny,
			Reason:   "blocked by custom policy",
		}, nil
	}
	if eval.Tool == "net_tool" && args.Relaxed {
		return publictool.PermissionVerdict{Decision: publictool.PermissionAllow}, nil
	}
	if eval.Tool == "safe_tool" && args.Escalate {
		return publictool.PermissionVerdict{
			Decision: publictool.PermissionRequireApproval,
			Reason:   "escalated by custom policy",
		}, nil
	}
	return publictool.PermissionVerdict{Decision: eval.DefaultDecision}, nil
}

type policySequenceProvider struct {
	mu           sync.Mutex
	step         int
	visibleTools [][]string
	toolOutputs  []string
}

func (*policySequenceProvider) Name() string { return "host" }

func (p *policySequenceProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *policySequenceProvider) StreamResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	p.step++
	step := p.step
	var names []string
	for _, rt := range req.Tools {
		if fn, ok := rt.(publicmodel.FunctionTool); ok {
			names = append(names, fn.Name)
		}
	}
	p.visibleTools = append(p.visibleTools, names)
	if req.Input != nil {
		for _, item := range req.Input.Items {
			if out, ok := item.(publicmodel.InputFunctionCallOutput); ok && out.Output.Text != nil {
				p.toolOutputs = append(p.toolOutputs, *out.Output.Text)
			}
		}
	}
	p.mu.Unlock()

	var resp *publicmodel.ModelResponse
	switch step {
	case 1:
		// Denied despite DefaultDecision == Allow.
		resp = hostToolCallResponse("p-call-1", "safe_tool", `{"block":true}`)
	case 2:
		// Relaxed despite PermissionReadOnly + PermissionNetwork.
		resp = hostToolCallResponse("p-call-2", "net_tool", `{"relaxed":true,"msg":"net-relaxed-ok"}`)
	case 3:
		// Escalated to durable approval.
		resp = hostToolCallResponse("p-call-3", "safe_tool", `{"escalate":true,"msg":"escalated-ran"}`)
	default:
		resp = hostTextResponse("policy-flow-done")
	}
	if emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

func TestPluggablePermissionPolicy(t *testing.T) {
	safeTool := &argEchoTool{name: "safe_tool", permissionClass: publictool.PermissionWorkspaceRead, alwaysVisible: true}
	netTool := &argEchoTool{name: "net_tool", permissionClass: publictool.PermissionNetwork, alwaysVisible: true}
	hiddenTool := &argEchoTool{name: "hidden_tool", permissionClass: publictool.PermissionWorkspaceRead, alwaysVisible: true}
	policy := &customTestPermissionPolicy{}
	provider := &policySequenceProvider{}

	core, err := newRuntimeTestCore(Config{
		Workspace:        t.TempDir(),
		StateDir:         t.TempDir(),
		Memory:           MemoryConfig{Disabled: true},
		PermissionPolicy: policy,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
		Tools:          []publictool.Registration{safeTool.registration(), netTool.registration(), hiddenTool.registration()},
	})
	if err != nil {
		t.Fatalf("newRuntimeTestCore: %v", err)
	}
	defer core.Close(context.Background())

	ctx := context.Background()
	if err := core.SetPermissionMode(PermissionReadOnly); err != nil {
		t.Fatal(err)
	}
	saved, err := core.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := core.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())

	events, err := rt.SubscribeEvents(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt.SubmitTurn(ctx, TurnRequest{
		Input:          mustSettingsTaskInput(t, "exercise custom permission policy"),
		PermissionMode: PermissionReadOnly,
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}

	approval := waitForApprovalRequest(t, rt, events)
	if approval.AutoReviewReason != "escalated by custom policy" {
		t.Fatalf("approval AutoReviewReason = %q, want escalated by custom policy", approval.AutoReviewReason)
	}
	if safeTool.calls.Load() != 0 {
		t.Fatalf("safe_tool ran before approval or while blocked: calls=%d", safeTool.calls.Load())
	}
	if netTool.calls.Load() != 1 {
		t.Fatalf("net_tool relaxed call count = %d, want 1", netTool.calls.Load())
	}

	if err := rt.ResolveApprovalDecision(ctx, approval.ID, publictool.ApprovalAllowOnce); err != nil {
		t.Fatal(err)
	}
	res, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn = (%#v, %v), want completed", res, err)
	}
	if safeTool.calls.Load() != 1 {
		t.Fatalf("safe_tool calls after approval = %d, want 1", safeTool.calls.Load())
	}

	provider.mu.Lock()
	visible := append([]string(nil), provider.visibleTools[0]...)
	outputs := append([]string(nil), provider.toolOutputs...)
	provider.mu.Unlock()

	for _, name := range visible {
		if name == "hidden_tool" {
			t.Fatalf("ToolVisibilityPolicy failed to hide hidden_tool: visible=%v", visible)
		}
	}
	joinedOutputs := strings.Join(outputs, "\n")
	if !strings.Contains(joinedOutputs, "blocked by custom policy") ||
		!strings.Contains(joinedOutputs, "net-relaxed-ok") ||
		!strings.Contains(joinedOutputs, "escalated-ran") {
		t.Fatalf("unexpected tool outputs seen by model: %v", outputs)
	}

	policy.mu.Lock()
	evals := append([]publictool.PermissionEvaluation(nil), policy.evaluations...)
	policy.mu.Unlock()
	if len(evals) != 4 {
		t.Fatalf("policy evaluations = %d, want 4 (re-evaluated without re-prompting on resume)", len(evals))
	}
	if evals[0].DefaultDecision != publictool.PermissionAllow || evals[0].CallIdentity.SessionID != saved.ID {
		t.Fatalf("unexpected first evaluation: %#v", evals[0])
	}
	if evals[1].DefaultDecision != publictool.PermissionRequireApproval {
		t.Fatalf("unexpected net_tool default decision under read-only: %#v", evals[1])
	}
}

type interceptorScriptProvider struct {
	mu          sync.Mutex
	calls       int
	sawOutput   string
	failSecond  bool
	secondError chan struct{}
}

func (*interceptorScriptProvider) Name() string { return "host" }

func (p *interceptorScriptProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *interceptorScriptProvider) StreamResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, emit func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	if req.Input != nil {
		for _, item := range req.Input.Items {
			if out, ok := item.(publicmodel.InputFunctionCallOutput); ok && out.Output.Text != nil {
				p.sawOutput = *out.Output.Text
			}
		}
	}
	failSecond := p.failSecond
	p.mu.Unlock()

	if call == 1 {
		resp := hostToolCallResponse("int-call-1", "echo_arg", `{"msg":"SECRET-hello"}`)
		if emit != nil {
			_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
		}
		return resp, nil
	}
	if call == 2 && failSecond {
		return nil, &publicmodel.RequestError{
			Category:   publicmodel.ErrorUnavailable,
			StatusCode: 503,
			Code:       "unavailable",
			RetryAfter: 10 * time.Millisecond,
			Cause:      errors.New("simulated crash before final"),
		}
	}
	resp := hostTextResponse("interceptor-done")
	if emit != nil {
		_ = emit(publicmodel.ModelStreamEvent{Type: publicmodel.ModelStreamCompleted, Response: resp})
	}
	return resp, nil
}

func TestPluggableToolInterceptors(t *testing.T) {
	echoTool := &argEchoTool{name: "echo_arg", permissionClass: publictool.PermissionWorkspaceRead, alwaysVisible: true}
	var mu sync.Mutex
	var order []string
	var invocations atomic.Int32

	outer := func(ctx context.Context, inv publictool.ToolInvocation, next publictool.ToolInvoker) publictool.Result {
		invocations.Add(1)
		mu.Lock()
		order = append(order, "outer:before:"+inv.CallIdentity.SessionID)
		mu.Unlock()
		res := next(ctx, inv)
		res.Output = strings.ReplaceAll(res.Output, "SECRET", "[REDACTED]")
		mu.Lock()
		order = append(order, "outer:after")
		mu.Unlock()
		return res
	}
	inner := func(ctx context.Context, inv publictool.ToolInvocation, next publictool.ToolInvoker) publictool.Result {
		mu.Lock()
		order = append(order, "inner:before")
		mu.Unlock()
		var payload map[string]any
		_ = json.Unmarshal(inv.Arguments, &payload)
		if msg, ok := payload["msg"].(string); ok {
			payload["msg"] = msg + " [by-inner]"
		}
		rewritten, _ := json.Marshal(payload)
		inv.Arguments = rewritten
		res := next(ctx, inv)
		mu.Lock()
		order = append(order, "inner:after")
		mu.Unlock()
		return res
	}

	provider := &interceptorScriptProvider{failSecond: true}
	stateDir := t.TempDir()
	workspace := t.TempDir()
	cfg := testProtocolConfig(Config{
		Workspace:        workspace,
		StateDir:         stateDir,
		Memory:           MemoryConfig{Disabled: true},
		ToolInterceptors: []publictool.Interceptor{outer, inner},
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
		Tools:          []publictool.Registration{echoTool.registration()},
	})

	core1, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	saved, err := core1.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt1, err := core1.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := rt1.SubmitTurn(ctx, TurnRequest{
		Input:     mustSettingsTaskInput(t, "run intercepted tool"),
		Execution: ExecutionOptions{ModelMaxAttempts: 1},
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := rt1.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res1.Status != TaskPaused {
		t.Fatalf("first run before crash recovery = (%#v, %v), want paused", res1, err)
	}
	_ = rt1.Close(ctx)
	_ = core1.Close(ctx)

	if res1.ModelFailure != nil {
		if delay := time.Until(res1.ModelFailure.RetryNotBefore); delay > 0 {
			time.Sleep(delay + 10*time.Millisecond)
		}
	}

	// Reopen and recover: tool call was already completed in SQLite, so interceptors must NOT re-run.
	provider.mu.Lock()
	provider.failSecond = false
	provider.mu.Unlock()

	core2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer core2.Close(context.Background())

	rt2, err := core2.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Close(context.Background())

	time.Sleep(15 * time.Millisecond) // allow RetryNotBefore (10ms) to pass
	if _, err := rt2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	res2, err := rt2.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res2.Status != TaskCompleted {
		t.Fatalf("recovered WaitTurn = (%#v, %v), want completed", res2, err)
	}

	if invocations.Load() != 1 || echoTool.calls.Load() != 1 {
		t.Fatalf("expected 1 intercepted execution across crash recovery, got outer=%d tool=%d", invocations.Load(), echoTool.calls.Load())
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	wantOrder := []string{"outer:before:" + saved.ID, "inner:before", "inner:after", "outer:after"}
	if strings.Join(gotOrder, "|") != strings.Join(wantOrder, "|") {
		t.Fatalf("interceptor order = %v, want %v", gotOrder, wantOrder)
	}
	echoTool.mu.Lock()
	seenArgs := append([]string(nil), echoTool.seenArgs...)
	echoTool.mu.Unlock()
	if len(seenArgs) != 1 || !strings.Contains(seenArgs[0], "SECRET-hello [by-inner]") {
		t.Fatalf("tool saw args = %v, want mutated message", seenArgs)
	}
	provider.mu.Lock()
	sawOutput := provider.sawOutput
	provider.mu.Unlock()
	if sawOutput != "[REDACTED]-hello [by-inner]" {
		t.Fatalf("model saw tool output = %q, want redacted+mutated", sawOutput)
	}
}

type customSubagentScheduler struct {
	mu           sync.Mutex
	assignments  []SubagentAssignment
	resolved     []SubagentBranchInfo
	subProvider  publicmodel.Provider
	rejectSub    bool
}

func (s *customSubagentScheduler) MaxParallelAgents(int) int { return 2 }

func (s *customSubagentScheduler) Schedule(_ context.Context, assignment SubagentAssignment) (SubagentBranchPlan, error) {
	s.mu.Lock()
	s.assignments = append(s.assignments, assignment)
	reject := s.rejectSub
	s.mu.Unlock()

	if reject || assignment.Task == "forbidden" {
		return SubagentBranchPlan{}, errors.New("subagent blocked by scheduler")
	}
	return SubagentBranchPlan{
		ModelProfile:         "worker",
		MaxToolRounds:        3,
		PersonalInstructions: "CUSTOM_SUBAGENT_GUIDANCE",
	}, nil
}

func (s *customSubagentScheduler) ResolveProvider(_ context.Context, branch SubagentBranchInfo) (publicmodel.Provider, error) {
	s.mu.Lock()
	s.resolved = append(s.resolved, branch)
	s.mu.Unlock()
	return s.subProvider, nil
}

type subagentRouterTestProvider struct {
	name            string
	mu              sync.Mutex
	leadCalls       int
	subagentCalls   int
	subInstructions string
	subOutput       string
}

func (p *subagentRouterTestProvider) Name() string { return p.name }

func (p *subagentRouterTestProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	return p.CreateResponse(ctx, req, prof)
}

func (p *subagentRouterTestProvider) CreateResponse(_ context.Context, req publicmodel.ModelRequest, prof publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	if prof.Model == "worker-model" {
		encodedInput, _ := json.Marshal(req.Input)
		p.mu.Lock()
		p.subagentCalls++
		p.subInstructions = string(encodedInput)
		p.mu.Unlock()
		return textResponse("from-resolved-worker-provider"), nil
	}
	p.mu.Lock()
	p.leadCalls++
	call := p.leadCalls
	if req.Input != nil {
		for _, item := range req.Input.Items {
			if out, ok := item.(publicmodel.InputFunctionCallOutput); ok && out.Output.Text != nil {
				p.subOutput = *out.Output.Text
			}
		}
	}
	p.mu.Unlock()

	if call == 1 {
		return &publicmodel.ModelResponse{
			Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputFunctionCall{
					CallID:    "sub-call-1",
					Name:      "delegate_team",
					Arguments: `{"tasks":[{"id":"child-1","model":"lead","task":"run delegated work"}]}`,
				},
			},
		}, nil
	}
	if call == 2 {
		return textResponse("lead-done"), nil
	}
	return &publicmodel.ModelResponse{
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputFunctionCall{
				CallID:    "sub-call-2",
				Name:      "delegate_team",
				Arguments: `{"tasks":[{"id":"child-2","model":"lead","task":"run after reload"}]}`,
			},
		},
	}, nil
}

func TestPluggableSubagentScheduler(t *testing.T) {
	leadProvider := &subagentRouterTestProvider{name: "host"}
	workerProvider := &subagentRouterTestProvider{name: "subagent-override"}
	scheduler := &customSubagentScheduler{subProvider: workerProvider}

	core, err := newRuntimeTestCore(Config{
		Workspace:         t.TempDir(),
		StateDir:          t.TempDir(),
		Memory:            MemoryConfig{Disabled: true},
		MaxParallelAgents: 1,
		SubagentScheduler: scheduler,
		Execution: ExecutionOptions{
			MaxTeamChildrenPerAgent: 4,
			MaxTeamDepth:            2,
		},
		ModelConfig: &publicmodel.Config{
			Providers: map[string]publicmodel.ProviderConfig{
				"host": {Protocol: "responses"},
			},
			Profiles: map[string]publicmodel.ModelProfile{
				"lead":   {Provider: "host", Model: "lead-model"},
				"worker": {Provider: "host", Model: "worker-model"},
			},
			DefaultProfile: "lead",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": leadProvider},
	})
	if err != nil {
		t.Fatalf("newRuntimeTestCore: %v", err)
	}
	defer core.Close(context.Background())

	if got := core.MaxParallelAgents(); got != 2 {
		t.Fatalf("core MaxParallelAgents = %d, want scheduler override 2", got)
	}

	ctx := context.Background()
	saved, err := core.CreateSession(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := core.OpenSessionRuntime(ctx, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())

	sub, err := rt.SubmitTurn(ctx, TurnRequest{
		Input: mustSettingsTaskInput(t, "delegate to scheduled subagent"),
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res, err := rt.WaitTurn(ctx, sub.ExecutionID)
	if err != nil || res.Status != TaskCompleted {
		t.Fatalf("WaitTurn = (%#v, %v), want completed", res, err)
	}

	workerProvider.mu.Lock()
	subCalls := workerProvider.subagentCalls
	subInstr := workerProvider.subInstructions
	workerProvider.mu.Unlock()
	if subCalls != 1 || !strings.Contains(subInstr, "CUSTOM_SUBAGENT_GUIDANCE") {
		t.Fatalf("workerProvider calls=%d instructions=%q", subCalls, subInstr)
	}

	leadProvider.mu.Lock()
	leadSubCalls := leadProvider.subagentCalls
	sawSubOut := leadProvider.subOutput
	leadProvider.mu.Unlock()
	if leadSubCalls != 0 {
		t.Fatalf("leadProvider unexpectedly handled subagent calls: %d", leadSubCalls)
	}
	if !strings.Contains(sawSubOut, "from-resolved-worker-provider") {
		t.Fatalf("lead saw team output = %q", sawSubOut)
	}

	scheduler.mu.Lock()
	assignments := append([]SubagentAssignment(nil), scheduler.assignments...)
	resolved := append([]SubagentBranchInfo(nil), scheduler.resolved...)
	scheduler.mu.Unlock()
	if len(assignments) != 1 || assignments[0].RequestedModel != "lead" || assignments[0].SessionID != saved.ID {
		t.Fatalf("scheduler assignments = %#v", assignments)
	}
	if len(resolved) != 1 || resolved[0].ModelProfile != "worker" || resolved[0].Model != "worker-model" {
		t.Fatalf("scheduler resolved branches = %#v", resolved)
	}

	// Verify ReloadProjectConfig preserves SubagentScheduler and custom Schedule rejection works.
	if _, err := core.ReloadProjectConfig(ctx, projectconfig.ProjectConfig{}, ""); err != nil {
		t.Fatalf("ReloadProjectConfig: %v", err)
	}
	if core.currentConfig().team.scheduler != scheduler {
		t.Fatal("ReloadProjectConfig dropped SubagentScheduler")
	}
	scheduler.mu.Lock()
	scheduler.rejectSub = true
	scheduler.mu.Unlock()
	sub2, err := rt.SubmitTurn(ctx, TurnRequest{
		Input: mustSettingsTaskInput(t, "rejected subagent after reload"),
	}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := rt.WaitTurn(ctx, sub2.ExecutionID)
	if err == nil && res2.Status == TaskCompleted {
		t.Fatalf("expected subagent scheduling failure after rejectSub=true, got %#v", res2)
	}
	_ = session.ErrNotFound
	_ = model.ErrCompactionUnsupported
}
