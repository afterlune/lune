package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
	publictool "github.com/afterlune/lune/core/tool"
)

type testContextCompactor struct {
	mu           sync.Mutex
	autoCompact  bool
	useSummarize bool
	calls        []ContextCompactionRequest
}

func (c *testContextCompactor) ShouldCompact(req ContextCompactionRequest) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.autoCompact && req.Request.Input != nil && len(req.Request.Input.Items) >= 3
}

func (c *testContextCompactor) Compact(ctx context.Context, req ContextCompactionRequest) (CompactionResult, error) {
	c.mu.Lock()
	c.calls = append(c.calls, req)
	useSummarize := c.useSummarize
	c.mu.Unlock()

	handoff := "compacted(" + req.Reason + ")"
	if useSummarize && req.Summarize != nil {
		summary, err := req.Summarize(ctx, publicmodel.ModelRequest{
			Model:        req.Request.Model,
			Instructions: "Summarize concisely.",
			Input:        publicmodel.NewResponseInputText("summarize this conversation"),
		})
		if err != nil {
			return CompactionResult{}, err
		}
		handoff = summary
	}

	var kept []publicmodel.InputItem
	kept = append(kept, publicmodel.InputMessage{
		Role:    publicmodel.RoleAssistant,
		Content: publicmodel.NewMessageText(handoff),
	})
	if req.Request.Input != nil {
		for i := len(req.Request.Input.Items) - 1; i >= 0; i-- {
			if msg, ok := req.Request.Input.Items[i].(publicmodel.InputMessage); ok && msg.Role == publicmodel.RoleUser && !isTestHostContext(msg) {
				kept = append(kept, msg)
				break
			}
		}
	}
	return CompactionResult{
		Items:     kept,
		Turns:     1,
		Mode:      "custom-window",
		Backend:   "custom-compactor",
		Compacted: true,
	}, nil
}

func isTestHostContext(msg publicmodel.InputMessage) bool {
	return msg.Role == publicmodel.RoleDeveloper && msg.Content.Text != nil && strings.HasPrefix(*msg.Content.Text, "[Lune runtime context]\n")
}

type compactorTestProvider struct {
	mu              sync.Mutex
	requests        []publicmodel.ModelRequest
	summaryCalls    int
	overflowFirst   bool
	overflowEmitted bool
}

func (*compactorTestProvider) Name() string { return "host" }

func (p *compactorTestProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *compactorTestProvider) StreamResponse(ctx context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if req.Instructions == "Summarize concisely." {
		p.summaryCalls++
		return &publicmodel.ModelResponse{
			ID:     "resp-summary",
			Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputMessage{
					ID: "msg-summary", Role: publicmodel.RoleAssistant, Status: "completed",
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "summary-from-helper"}},
				},
			},
		}, nil
	}

	p.requests = append(p.requests, req)
	if p.overflowFirst && !p.overflowEmitted {
		p.overflowEmitted = true
		return nil, &publicmodel.RequestError{
			Category:   publicmodel.ErrorContextWindow,
			StatusCode: 400,
			Code:       "context_length_exceeded",
		}
	}

	return &publicmodel.ModelResponse{
		ID:     "resp-main",
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputMessage{
				ID: "msg-main", Role: publicmodel.RoleAssistant, Status: "completed",
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "ok"}},
			},
		},
	}, nil
}

func TestPluggableContextCompactor(t *testing.T) {
	t.Run("auto_trigger_and_manual_compact", func(t *testing.T) {
		compactor := &testContextCompactor{autoCompact: true, useSummarize: true}
		provider := &compactorTestProvider{}

		core, err := newRuntimeTestCore(Config{
			Workspace:        t.TempDir(),
			StateDir:         t.TempDir(),
			Memory:           MemoryConfig{Disabled: true},
			ContextCompactor: compactor,
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
		})
		if err != nil {
			t.Fatalf("newRuntimeTestCore: %v", err)
		}
		defer core.Close(context.Background())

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

		events, err := rt.SubscribeEvents(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}

		sub1, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "turn one")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		res1, err := rt.WaitTurn(ctx, sub1.ExecutionID)
		if err != nil || res1.Status != TaskCompleted {
			t.Fatalf("turn 1 = (%#v, %v), want completed", res1, err)
		}

		sub2, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "turn two")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		res2, err := rt.WaitTurn(ctx, sub2.ExecutionID)
		if err != nil || res2.Status != TaskCompleted {
			t.Fatalf("turn 2 = (%#v, %v), want completed", res2, err)
		}

		compactor.mu.Lock()
		callCount := len(compactor.calls)
		var firstCall ContextCompactionRequest
		if callCount > 0 {
			firstCall = compactor.calls[0]
		}
		compactor.mu.Unlock()
		if callCount != 1 {
			t.Fatalf("compactor auto calls = %d, want 1", callCount)
		}
		if firstCall.Reason != "threshold" || firstCall.Force {
			t.Fatalf("auto call = (%q, force=%t), want (threshold, false)", firstCall.Reason, firstCall.Force)
		}

		provider.mu.Lock()
		reqs := append([]publicmodel.ModelRequest(nil), provider.requests...)
		summaryCalls := provider.summaryCalls
		provider.mu.Unlock()
		if summaryCalls != 1 {
			t.Fatalf("summary helper calls = %d, want 1", summaryCalls)
		}
		if len(reqs) != 2 || reqs[1].Input == nil || len(reqs[1].Input.Items) == 0 {
			t.Fatalf("expected 2 main requests with compacted input on turn 2, got %d", len(reqs))
		}
		firstMsg, ok := reqs[1].Input.Items[0].(publicmodel.InputMessage)
		if !ok || firstMsg.Content.Text == nil || *firstMsg.Content.Text != "summary-from-helper" {
			t.Fatalf("turn 2 first item = %#v, want summary-from-helper", reqs[1].Input.Items[0])
		}

		var sawCustomEvent bool
		deadline := time.After(2 * time.Second)
	drainEvents:
		for !sawCustomEvent {
			select {
			case ev, ok := <-events:
				if !ok {
					break drainEvents
				}
				if ev.Kind == EventContextCompaction && ev.Compaction != nil && ev.Compaction.Stage == "completed" && ev.Compaction.Mode == "custom-compactor" {
					sawCustomEvent = true
				}
			case <-deadline:
				break drainEvents
			}
		}
		if !sawCustomEvent {
			t.Fatal("missing custom-compactor completed compaction event")
		}

		manualRes, err := core.Compact(ctx, saved.ID)
		if err != nil {
			t.Fatalf("Core.Compact: %v", err)
		}
		if !manualRes.Compacted || manualRes.Backend != "custom-compactor" {
			t.Fatalf("manual compact = %+v, want compacted custom-compactor", manualRes)
		}
		compactor.mu.Lock()
		totalCalls := len(compactor.calls)
		lastCall := compactor.calls[totalCalls-1]
		compactor.mu.Unlock()
		if totalCalls != 2 || !lastCall.Force || lastCall.Reason != "manual" {
			t.Fatalf("manual compactor call = (%d, %q, force=%t), want (2, manual, true)", totalCalls, lastCall.Reason, lastCall.Force)
		}
	})

	t.Run("overflow_recovery", func(t *testing.T) {
		compactor := &testContextCompactor{autoCompact: false}
		provider := &compactorTestProvider{overflowFirst: true}

		core, err := newRuntimeTestCore(Config{
			Workspace:        t.TempDir(),
			StateDir:         t.TempDir(),
			Memory:           MemoryConfig{Disabled: true},
			ContextCompactor: compactor,
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
		})
		if err != nil {
			t.Fatalf("newRuntimeTestCore: %v", err)
		}
		defer core.Close(context.Background())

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

		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "overflow me")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		res, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != TaskCompleted {
			t.Fatalf("overflow turn = (%#v, %v), want completed", res, err)
		}

		compactor.mu.Lock()
		calls := append([]ContextCompactionRequest(nil), compactor.calls...)
		compactor.mu.Unlock()
		if len(calls) != 1 || calls[0].Reason != "overflow" || !calls[0].Force {
			t.Fatalf("overflow calls = %+v, want single forced overflow compaction", calls)
		}
		provider.mu.Lock()
		reqs := append([]publicmodel.ModelRequest(nil), provider.requests...)
		provider.mu.Unlock()
		if len(reqs) != 2 || reqs[1].Input == nil || len(reqs[1].Input.Items) == 0 {
			t.Fatalf("expected retry after overflow compaction, got %d requests", len(reqs))
		}
		msg, ok := reqs[1].Input.Items[0].(publicmodel.InputMessage)
		if !ok || msg.Content.Text == nil || *msg.Content.Text != "compacted(overflow)" {
			t.Fatalf("retry first item = %#v, want compacted(overflow)", reqs[1].Input.Items[0])
		}
	})
}

type testInstructionProvider struct {
	mu       sync.Mutex
	requests []InstructionLoadRequest
}

func (p *testInstructionProvider) LoadInstructions(_ context.Context, req InstructionLoadRequest) ([]ProjectInstruction, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	if req.ToolName == "" {
		return []ProjectInstruction{{Path: "policy://task", Content: "Follow custom task policy."}}, nil
	}
	for _, existing := range req.Existing {
		if existing.Path == "policy://tool" {
			return nil, nil
		}
	}
	return []ProjectInstruction{{Path: "policy://tool", Content: "Follow custom tool policy."}}, nil
}

type testRuntimeContextBuilder struct {
	mu     sync.Mutex
	inputs []RuntimeContextInput
}

func (b *testRuntimeContextBuilder) BuildContext(_ context.Context, input RuntimeContextInput) (RuntimeContextOutput, error) {
	b.mu.Lock()
	b.inputs = append(b.inputs, input)
	b.mu.Unlock()

	var paths []string
	for _, ins := range input.ProjectInstructions {
		if strings.TrimSpace(ins.Content) != "" {
			paths = append(paths, ins.Path+"="+ins.Content)
		}
	}
	return RuntimeContextOutput{
		SystemPrompt:   "CUSTOM_SYSTEM_PROMPT",
		RuntimeContext: "CUSTOM_CONTEXT[" + strings.Join(paths, ";") + "]",
	}, nil
}

type instructionContextTestProvider struct {
	mu       sync.Mutex
	step     int
	requests []publicmodel.ModelRequest
}

func (*instructionContextTestProvider) Name() string { return "host" }

func (p *instructionContextTestProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *instructionContextTestProvider) StreamResponse(_ context.Context, req publicmodel.ModelRequest, _ publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	p.mu.Lock()
	p.step++
	step := p.step
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	switch step {
	case 1:
		return &publicmodel.ModelResponse{
			ID: "resp-1", Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputFunctionCall{CallID: "call-hint-1", Name: "safe_tool", Arguments: `{"msg":"first"}`},
			},
		}, nil
	case 2:
		return &publicmodel.ModelResponse{
			ID: "resp-2", Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputFunctionCall{CallID: "call-hint-2", Name: "safe_tool", Arguments: `{"msg":"second"}`},
			},
		}, nil
	default:
		return &publicmodel.ModelResponse{
			ID: "resp-final", Status: "completed",
			Output: []publicmodel.ResponseOutputItem{
				publicmodel.OutputMessage{
					ID: "msg-final", Role: publicmodel.RoleAssistant, Status: "completed",
					Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "done"}},
				},
			},
		}, nil
	}
}

func TestPluggableInstructionProviderAndRuntimeContextBuilder(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("DISK_AGENTS_SHOULD_NOT_LOAD"), 0644); err != nil {
		t.Fatal(err)
	}

	safeTool := &argEchoTool{name: "safe_tool", permissionClass: publictool.PermissionWorkspaceRead, alwaysVisible: true}
	instrProvider := &testInstructionProvider{}
	ctxBuilder := &testRuntimeContextBuilder{}
	provider := &instructionContextTestProvider{}

	core, err := newRuntimeTestCore(Config{
		Workspace:             workspace,
		StateDir:              t.TempDir(),
		Memory:                MemoryConfig{Disabled: true},
		InstructionProvider:   instrProvider,
		RuntimeContextBuilder: ctxBuilder,
		ModelConfig: &publicmodel.Config{
			Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
			Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
			DefaultProfile: "host",
		},
		ModelProviders: map[string]publicmodel.Provider{"host": provider},
		Tools:          []publictool.Registration{safeTool.registration()},
	})
	if err != nil {
		t.Fatalf("newRuntimeTestCore: %v", err)
	}
	defer core.Close(context.Background())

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

	sub1, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "turn one")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res1, err := rt.WaitTurn(ctx, sub1.ExecutionID)
	if err != nil || res1.Status != TaskCompleted {
		t.Fatalf("turn 1 = (%#v, %v), want completed", res1, err)
	}

	sub2, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "turn two")}, StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := rt.WaitTurn(ctx, sub2.ExecutionID)
	if err != nil || res2.Status != TaskCompleted {
		t.Fatalf("turn 2 = (%#v, %v), want completed", res2, err)
	}

	if safeTool.calls.Load() != 1 {
		t.Fatalf("safe_tool calls = %d, want 1 (blocked on first instruction discovery, allowed on second)", safeTool.calls.Load())
	}

	provider.mu.Lock()
	reqs := append([]publicmodel.ModelRequest(nil), provider.requests...)
	provider.mu.Unlock()
	if len(reqs) != 4 {
		t.Fatalf("model requests = %d, want 4", len(reqs))
	}

	countContextMsgs := func(input *publicmodel.ResponseInput) (int, []string) {
		if input == nil {
			return 0, nil
		}
		var texts []string
		for _, item := range input.Items {
			msg, ok := item.(publicmodel.InputMessage)
			if ok && isTestHostContext(msg) {
				texts = append(texts, *msg.Content.Text)
			}
		}
		return len(texts), texts
	}

	for i, req := range reqs {
		if req.Instructions != "CUSTOM_SYSTEM_PROMPT" {
			t.Fatalf("request %d instructions = %q, want CUSTOM_SYSTEM_PROMPT", i, req.Instructions)
		}
		encoded, _ := json.Marshal(req)
		if strings.Contains(string(encoded), "DISK_AGENTS_SHOULD_NOT_LOAD") {
			t.Fatalf("request %d leaked disk AGENTS.md despite InstructionProvider", i)
		}
	}

	cnt0, texts0 := countContextMsgs(reqs[0].Input)
	if cnt0 != 1 || !strings.Contains(texts0[0], "policy://task=Follow custom task policy.") {
		t.Fatalf("req 0 host context = %v, want task policy only", texts0)
	}
	cnt1, texts1 := countContextMsgs(reqs[1].Input)
	if cnt1 != 2 || !strings.Contains(texts1[1], "policy://tool=Follow custom tool policy.") {
		t.Fatalf("req 1 host context = %v, want updated tool policy", texts1)
	}
	cnt2, _ := countContextMsgs(reqs[2].Input)
	if cnt2 != 2 {
		t.Fatalf("req 2 host context count = %d, want 2 (no duplicate append when unchanged)", cnt2)
	}
	cnt3, texts3 := countContextMsgs(reqs[3].Input)
	if cnt3 != 3 || !strings.Contains(texts3[2], "policy://task=Follow custom task policy.") || strings.Contains(texts3[2], "policy://tool") {
		t.Fatalf("req 3 host context = %v, want fresh task context on turn 2", texts3)
	}

	instrProvider.mu.Lock()
	loadReqs := append([]InstructionLoadRequest(nil), instrProvider.requests...)
	instrProvider.mu.Unlock()
	var sawInitial, sawTool bool
	for _, lr := range loadReqs {
		if lr.ToolName == "" && lr.SessionID == saved.ID && lr.ExecutionID != "" {
			sawInitial = true
		}
		if lr.ToolName == "safe_tool" && lr.SessionID == saved.ID {
			sawTool = true
		}
	}
	if !sawInitial || !sawTool {
		t.Fatalf("InstructionProvider load requests missing expected calls: %+v", loadReqs)
	}
}

type scriptedRetryPolicy struct {
	mu     sync.Mutex
	inputs []ModelRetryInput
	decide func(ModelRetryInput) ModelRetryDecision
}

func (p *scriptedRetryPolicy) EvaluateRetry(_ context.Context, input ModelRetryInput) ModelRetryDecision {
	p.mu.Lock()
	p.inputs = append(p.inputs, input)
	p.mu.Unlock()
	return p.decide(input)
}

type failingSequenceProvider struct {
	attempts atomic.Int32
	failFunc func(attempt int) error
}

func (*failingSequenceProvider) Name() string { return "host" }

func (p *failingSequenceProvider) CreateResponse(ctx context.Context, req publicmodel.ModelRequest, profile publicmodel.ModelProfile) (*publicmodel.ModelResponse, error) {
	return p.StreamResponse(ctx, req, profile, nil)
}

func (p *failingSequenceProvider) StreamResponse(_ context.Context, _ publicmodel.ModelRequest, _ publicmodel.ModelProfile, _ func(publicmodel.ModelStreamEvent) error) (*publicmodel.ModelResponse, error) {
	attempt := int(p.attempts.Add(1))
	if err := p.failFunc(attempt); err != nil {
		return nil, err
	}
	return &publicmodel.ModelResponse{
		ID:     "resp-recovered",
		Status: "completed",
		Output: []publicmodel.ResponseOutputItem{
			publicmodel.OutputMessage{
				ID: "msg-recovered", Role: publicmodel.RoleAssistant, Status: "completed",
				Content: []publicmodel.OutputContentPart{publicmodel.OutputText{Text: "recovered"}},
			},
		},
	}, nil
}

func TestPluggableModelRetryPolicy(t *testing.T) {
	t.Run("custom_retry_non_request_error", func(t *testing.T) {
		policy := &scriptedRetryPolicy{
			decide: func(input ModelRetryInput) ModelRetryDecision {
				if input.Attempt == 1 {
					return ModelRetryDecision{
						Action:   ModelRetryWait,
						Delay:    0,
						Category: publicmodel.ErrorUnavailable,
					}
				}
				return ModelRetryDecision{Action: ModelRetryFail}
			},
		}
		provider := &failingSequenceProvider{
			failFunc: func(attempt int) error {
				if attempt == 1 {
					return errors.New("transient custom backend glitch")
				}
				return nil
			},
		}

		core, err := newRuntimeTestCore(Config{
			Workspace:        t.TempDir(),
			StateDir:         t.TempDir(),
			Memory:           MemoryConfig{Disabled: true},
			ModelRetryPolicy: policy,
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
		})
		if err != nil {
			t.Fatalf("newRuntimeTestCore: %v", err)
		}
		defer core.Close(context.Background())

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

		events, err := rt.SubscribeEvents(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "retry once")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		res, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != TaskCompleted {
			t.Fatalf("WaitTurn = (%#v, %v), want completed", res, err)
		}
		if provider.attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", provider.attempts.Load())
		}

		policy.mu.Lock()
		inputs := append([]ModelRetryInput(nil), policy.inputs...)
		policy.mu.Unlock()
		if len(inputs) != 1 || inputs[0].DefaultDecision.Action != ModelRetryFail {
			t.Fatalf("policy inputs = %+v, want single non-RequestError with default fail", inputs)
		}

		var sawRetry bool
		deadline := time.After(2 * time.Second)
	drain:
		for !sawRetry {
			select {
			case ev, ok := <-events:
				if !ok {
					break drain
				}
				if ev.Kind == EventModelRetry && ev.ModelFailure != nil && ev.ModelFailure.Category == publicmodel.ErrorUnavailable {
					sawRetry = true
				}
			case <-deadline:
				break drain
			}
		}
		if !sawRetry {
			t.Fatal("missing EventModelRetry for custom retry policy")
		}
	})

	t.Run("convert_pause_to_fail", func(t *testing.T) {
		policy := &scriptedRetryPolicy{
			decide: func(ModelRetryInput) ModelRetryDecision {
				return ModelRetryDecision{Action: ModelRetryFail}
			},
		}
		provider := &failingSequenceProvider{
			failFunc: func(int) error {
				return &publicmodel.RequestError{Category: publicmodel.ErrorRateLimit, StatusCode: 429}
			},
		}

		core, err := newRuntimeTestCore(Config{
			Workspace:        t.TempDir(),
			StateDir:         t.TempDir(),
			Memory:           MemoryConfig{Disabled: true},
			ModelRetryPolicy: policy,
			Execution:        ExecutionOptions{ModelMaxAttempts: 1},
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
		})
		if err != nil {
			t.Fatalf("newRuntimeTestCore: %v", err)
		}
		defer core.Close(context.Background())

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

		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "fail fast")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		res, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || res.Status != TaskFailed {
			t.Fatalf("WaitTurn = (%#v, %v), want TaskFailed", res, err)
		}
		pending, err := rt.PendingRequests(ctx)
		if err != nil || len(pending) != 0 {
			t.Fatalf("PendingRequests = (%+v, %v), want none", pending, err)
		}
	})

	t.Run("pause_and_resume_recovery", func(t *testing.T) {
		policy := &scriptedRetryPolicy{
			decide: func(ModelRetryInput) ModelRetryDecision {
				return ModelRetryDecision{Action: ModelRetryPause, Delay: 0}
			},
		}
		provider := &failingSequenceProvider{
			failFunc: func(attempt int) error {
				if attempt == 1 {
					return &publicmodel.RequestError{Category: publicmodel.ErrorRateLimit, StatusCode: 429}
				}
				return nil
			},
		}

		core, err := newRuntimeTestCore(Config{
			Workspace:        t.TempDir(),
			StateDir:         t.TempDir(),
			Memory:           MemoryConfig{Disabled: true},
			ModelRetryPolicy: policy,
			Execution:        ExecutionOptions{ModelMaxAttempts: 1},
			ModelConfig: &publicmodel.Config{
				Providers:      map[string]publicmodel.ProviderConfig{"host": {Protocol: "responses"}},
				Profiles:       map[string]publicmodel.ModelProfile{"host": {Provider: "host", Model: "test-model"}},
				DefaultProfile: "host",
			},
			ModelProviders: map[string]publicmodel.Provider{"host": provider},
		})
		if err != nil {
			t.Fatalf("newRuntimeTestCore: %v", err)
		}
		defer core.Close(context.Background())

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

		sub, err := rt.SubmitTurn(ctx, TurnRequest{Input: mustSettingsTaskInput(t, "pause then recover")}, StartIfIdle)
		if err != nil {
			t.Fatal(err)
		}
		paused, err := rt.WaitTurn(ctx, sub.ExecutionID)
		if err != nil || paused.Status != TaskPaused || paused.ModelFailure == nil {
			t.Fatalf("WaitTurn = (%#v, %v), want TaskPaused with ModelFailure", paused, err)
		}
		pending, err := rt.PendingRequests(ctx)
		if err != nil || len(pending) != 1 || pending[0].Kind != PendingModelRecoveryRequest {
			t.Fatalf("PendingRequests = (%+v, %v), want PendingModelRecoveryRequest", pending, err)
		}

		completed, err := core.ResumeTask(ctx, saved.ID)
		if err != nil || completed.Status != TaskCompleted || completed.ModelFailure != nil {
			t.Fatalf("ResumeTask = (%#v, %v), want TaskCompleted", completed, err)
		}
		if provider.attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", provider.attempts.Load())
		}
	})
}
