package agentgraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

type barrierReadTool struct {
	name    string
	entered chan string
	release chan struct{}
}

func (t *barrierReadTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *barrierReadTool) Run(ctx context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	t.entered <- args.ID
	select {
	case <-t.release:
		return tool.Result{Output: "ok:" + args.ID}
	case <-ctx.Done():
		return tool.Result{Err: ctx.Err()}
	}
}

type orderedEventTool struct {
	name   string
	mu     *sync.Mutex
	events *[]string
}

func (t *orderedEventTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *orderedEventTool) Run(_ context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	t.mu.Lock()
	*t.events = append(*t.events, args.ID)
	t.mu.Unlock()
	return tool.Result{Output: "out:" + args.ID}
}

type blockingReadTool struct {
	name string
}

func (t blockingReadTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (blockingReadTool) Run(ctx context.Context, _ json.RawMessage) tool.Result {
	<-ctx.Done()
	return tool.Result{Err: ctx.Err()}
}

func TestAgentGraphExecutesReadOnlyToolsInParallelWithDeterministicOrder(t *testing.T) {
	readTool := &barrierReadTool{
		name:    "read_barrier",
		entered: make(chan string, 3),
		release: make(chan struct{}),
	}
	registry, err := tool.NewRegistry(
		toolRegistration(readTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"c1","name":"read_barrier","arguments":"{\"id\":\"first\"}"},
			{"type":"function_call","call_id":"c2","name":"read_barrier","arguments":"{\"id\":\"second\"}"},
			{"type":"function_call","call_id":"c3","name":"read_barrier","arguments":"{\"id\":\"third\"}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"all done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	input, err := model.NewResponseInput("parallel reads")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan graph.Result[State], 1)
	startErr := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_, result, err := agent.Start(ctx, "parallel-reads", nil, input, TaskOptions{}, store, graph.Options{})
		if err != nil {
			startErr <- err
			return
		}
		done <- result
	}()

	seen := make([]string, 0, 3)
	for len(seen) < 3 {
		select {
		case id := <-readTool.entered:
			seen = append(seen, id)
		case err := <-startErr:
			t.Fatalf("Start failed before barrier completed: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for parallel read tools to start (started=%v)", seen)
		}
	}
	close(readTool.release)

	var result graph.Result[State]
	select {
	case err := <-startErr:
		t.Fatalf("Start: %v", err)
	case result = <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for agent completion: %v", ctx.Err())
	}
	if result.Status != graph.StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v, want completed", result)
	}
	if len(requester.requests) != 2 || requester.requests[1].Input == nil || requester.requests[1].Input.Items == nil {
		t.Fatalf("unexpected second request: %#v", requester.requests)
	}
	var outputOrder []string
	for _, item := range requester.requests[1].Input.Items {
		if out, ok := item.(model.InputFunctionCallOutput); ok {
			outputOrder = append(outputOrder, fmt.Sprintf("%s=%s", out.CallID, *out.Output.Text))
		}
	}
	want := []string{"c1=ok:first", "c2=ok:second", "c3=ok:third"}
	if strings.Join(outputOrder, ",") != strings.Join(want, ",") {
		t.Fatalf("output order = %v, want %v", outputOrder, want)
	}
}

func TestAgentGraphMixedReadWriteBatchPreservesWriteBarrier(t *testing.T) {
	var mu sync.Mutex
	var events []string
	readDone := make(chan string, 2)
	readStarted := make(chan struct{})

	readTool := &barrierOrOrderedMixedTool{
		name:     "read_item",
		mu:       &mu,
		events:   &events,
		entered:  readDone,
		release:  readStarted,
	}
	writeTool := &orderedEventTool{name: "write_item", mu: &mu, events: &events}

	registry, err := tool.NewRegistry(
		toolRegistration(readTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
		toolRegistration(writeTool, model.ToolCategory{}, model.ToolPermissionWorkspaceWrite, false),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"r1","name":"read_item","arguments":"{\"id\":\"r1\"}"},
			{"type":"function_call","call_id":"r2","name":"read_item","arguments":"{\"id\":\"r2\"}"},
			{"type":"function_call","call_id":"w1","name":"write_item","arguments":"{\"id\":\"w1\"}"},
			{"type":"function_call","call_id":"r3","name":"read_item","arguments":"{\"id\":\"r3\"}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	input, err := model.NewResponseInput("mixed batch")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan graph.Result[State], 1)
	errCh := make(chan error, 1)
	go func() {
		_, res, runErr := agent.Start(ctx, "mixed-batch", nil, input, TaskOptions{}, store, graph.Options{})
		if runErr != nil {
			errCh <- runErr
			return
		}
		done <- res
	}()

	// r1 and r2 must both start before write_item runs; r3 runs after write_item.
	for i := 0; i < 2; i++ {
		select {
		case <-readDone:
		case runErr := <-errCh:
			t.Fatalf("unexpected error waiting for parallel prefix: %v", runErr)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for r1/r2 barrier")
		}
	}
	mu.Lock()
	for _, ev := range events {
		if ev == "w1" || ev == "r3" {
			t.Fatalf("write or trailing read executed before initial parallel read batch released: %v", events)
		}
	}
	mu.Unlock()
	close(readStarted)

	select {
	case runErr := <-errCh:
		t.Fatalf("Start: %v", runErr)
	case res := <-done:
		if res.Status != graph.StatusCompleted {
			t.Fatalf("status = %v, want completed", res.Status)
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for completion")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 || events[2] != "w1" || events[3] != "r3" {
		t.Fatalf("execution barrier order = %v, want [r1/r2 in parallel, w1, r3]", events)
	}
}

type barrierOrOrderedMixedTool struct {
	name    string
	mu      *sync.Mutex
	events  *[]string
	entered chan string
	release chan struct{}
}

func (t *barrierOrOrderedMixedTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *barrierOrOrderedMixedTool) Run(ctx context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	if args.ID == "r1" || args.ID == "r2" {
		t.entered <- args.ID
		select {
		case <-t.release:
		case <-ctx.Done():
			return tool.Result{Err: ctx.Err()}
		}
	}
	t.mu.Lock()
	*t.events = append(*t.events, args.ID)
	t.mu.Unlock()
	return tool.Result{Output: "ok:" + args.ID}
}

func TestAgentGraphEnforcesPerToolMetadataTimeout(t *testing.T) {
	registry, err := tool.NewRegistry(
		tool.ToolRegistration{
			Tool: blockingReadTool{name: "hanging_read"},
			Metadata: model.ToolMetadata{
				PermissionClass: model.ToolPermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
				Timeout:         40 * time.Millisecond,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"hang_1","name":"hanging_read","arguments":"{}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered after timeout"}]}]}`),
	}}
	agent, err := New(requester, registry)
	if err != nil {
		t.Fatal(err)
	}
	input, err := model.NewResponseInput("run hanging tool")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, result, err := agent.Start(ctx, "per-tool-timeout", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start: %v", err)
	}
	if err != nil {
		t.Fatalf("Start returned error: %v", err)
	}
	if result.Status != graph.StatusCompleted || result.Final == nil || result.Final.FinalResponse == nil {
		t.Fatalf("result = %#v, want completed after tool timeout", result)
	}
	encodedResp, err := json.Marshal(result.Final.FinalResponse)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encodedResp), "recovered after timeout") {
		t.Fatalf("final response = %s, want recovered after timeout", encodedResp)
	}
	encoded, err := json.Marshal(requester.requests[1].Input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), context.DeadlineExceeded.Error()) {
		t.Fatalf("second request input %s missing context deadline exceeded", encoded)
	}
}

type largeOutputReadTool struct {
	name    string
	payload string
}

func (t largeOutputReadTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t largeOutputReadTool) Run(_ context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	return tool.Result{Output: args.ID + ":" + t.payload}
}

func TestAgentGraphDoesNotBatchTrimLargeParallelToolOutputs(t *testing.T) {
	t.Setenv("LUNE_TOOL_OUTPUT_DIR", t.TempDir())
	payload := strings.Repeat("0123456789abcdef0123456789abcdef01234567\n", 1450) // ~60 KB each; 5 calls ~300 KB (> old 256 KB batch limit)
	registry, err := tool.NewRegistry(
		toolRegistration(largeOutputReadTool{name: "large_read", payload: payload}, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.SetPermissionMode(tool.PermissionModeWorkspace); err != nil {
		t.Fatal(err)
	}
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"c1","name":"large_read","arguments":"{\"id\":\"p1\"}"},
			{"type":"function_call","call_id":"c2","name":"large_read","arguments":"{\"id\":\"p2\"}"},
			{"type":"function_call","call_id":"c3","name":"large_read","arguments":"{\"id\":\"p3\"}"},
			{"type":"function_call","call_id":"c4","name":"large_read","arguments":"{\"id\":\"p4\"}"},
			{"type":"function_call","call_id":"c5","name":"large_read","arguments":"{\"id\":\"p5\"}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	input, err := model.NewResponseInput("parallel large reads")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}
	_, result, err := agent.Start(context.Background(), "no-batch-trim", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Status != graph.StatusCompleted {
		t.Fatalf("status = %v, want completed", result.Status)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requester.requests))
	}
	seenOutputs := 0
	for _, item := range requester.requests[1].Input.Items {
		out, ok := item.(model.InputFunctionCallOutput)
		if !ok {
			continue
		}
		seenOutputs++
		if out.Output.Text == nil || !strings.HasSuffix(*out.Output.Text, payload) {
			t.Fatalf("tool output %s was modified or truncated", out.CallID)
		}
		if strings.Contains(*out.Output.Text, "Warning: truncated output") {
			t.Fatalf("tool output %s was unexpectedly batch-truncated", out.CallID)
		}
	}
	if seenOutputs != 5 {
		t.Fatalf("seenOutputs = %d, want 5", seenOutputs)
	}
}

type rollingReadTool struct {
	name    string
	entered chan string
	gates   map[string]chan struct{}
}

func (t *rollingReadTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *rollingReadTool) Run(ctx context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	t.entered <- args.ID
	if gate, ok := t.gates[args.ID]; ok {
		select {
		case <-gate:
		case <-ctx.Done():
			return tool.Result{Err: ctx.Err()}
		}
	}
	return tool.Result{Output: "ok:" + args.ID}
}

func TestAgentGraphRollingPoolReplenishesBeforeSlowSiblingCompletes(t *testing.T) {
	slowGate := make(chan struct{})
	fastGate := make(chan struct{})
	tl := &rollingReadTool{
		name:    "rolling_read",
		entered: make(chan string, 4),
		gates: map[string]chan struct{}{
			"slow1": slowGate,
			"fast2": fastGate,
		},
	}
	registry, err := tool.NewRegistry(
		toolRegistration(tl, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"c1","name":"rolling_read","arguments":"{\"id\":\"slow1\"}"},
			{"type":"function_call","call_id":"c2","name":"rolling_read","arguments":"{\"id\":\"fast2\"}"},
			{"type":"function_call","call_id":"c3","name":"rolling_read","arguments":"{\"id\":\"third3\"}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
		Execution:             ExecutionOptions{MaxConcurrency: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	input, _ := model.NewResponseInput("rolling pool test")
	store, _ := memory.New[State](graph.JSONClone[State])

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan graph.Result[State], 1)
	errCh := make(chan error, 1)
	go func() {
		_, res, runErr := agent.Start(ctx, "rolling-pool", nil, input, TaskOptions{}, store, graph.Options{})
		if runErr != nil {
			errCh <- runErr
			return
		}
		done <- res
	}()

	// With MaxConcurrency=2, only slow1 and fast2 may enter initially; third3 must wait.
	var initial []string
	for len(initial) < 2 {
		select {
		case id := <-tl.entered:
			if id == "third3" {
				t.Fatalf("third3 started before MaxConcurrency=2 slots freed (initial=%v)", initial)
			}
			initial = append(initial, id)
		case err := <-errCh:
			t.Fatalf("unexpected error waiting for initial 2 slots: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for initial 2 slots (initial=%v)", initial)
		}
	}
	select {
	case unexpected := <-tl.entered:
		t.Fatalf("third call %q bypassed MaxConcurrency=2 limit", unexpected)
	case <-time.After(15 * time.Millisecond):
	}

	// Releasing fast2 while slow1 stays blocked must replenish the rolling pool with third3 immediately.
	close(fastGate)
	select {
	case id := <-tl.entered:
		if id != "third3" {
			t.Fatalf("expected third3 to replenish slot, got %q", id)
		}
	case err := <-errCh:
		t.Fatalf("unexpected error waiting for rolling replenishment: %v", err)
	case <-ctx.Done():
		t.Fatalf("third3 did not start while slow1 was still blocked; rolling pool stalled")
	}
	close(slowGate)

	var res graph.Result[State]
	select {
	case err := <-errCh:
		t.Fatalf("Start: %v", err)
	case res = <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for completion")
	}
	if res.Status != graph.StatusCompleted || len(requester.requests) != 2 {
		t.Fatalf("status=%v requests=%d", res.Status, len(requester.requests))
	}
	var order []string
	for _, item := range requester.requests[1].Input.Items {
		if out, ok := item.(model.InputFunctionCallOutput); ok {
			order = append(order, out.CallID+"="+*out.Output.Text)
		}
	}
	want := []string{"c1=ok:slow1", "c2=ok:fast2", "c3=ok:third3"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("model output order = %v, want %v", order, want)
	}
}

func TestAgentGraphParallelPoolStopsReplenishingOnCancelAndDrains(t *testing.T) {
	blocker := make(chan struct{})
	tl := &rollingReadTool{
		name:    "cancellable_read",
		entered: make(chan string, 4),
		gates: map[string]chan struct{}{
			"c1": blocker,
			"c2": blocker,
			"c3": blocker,
			"c4": blocker,
		},
	}
	registry, err := tool.NewRegistry(
		toolRegistration(tl, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"c1","name":"cancellable_read","arguments":"{\"id\":\"c1\"}"},
			{"type":"function_call","call_id":"c2","name":"cancellable_read","arguments":"{\"id\":\"c2\"}"},
			{"type":"function_call","call_id":"c3","name":"cancellable_read","arguments":"{\"id\":\"c3\"}"},
			{"type":"function_call","call_id":"c4","name":"cancellable_read","arguments":"{\"id\":\"c4\"}"}
		]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
		Execution:             ExecutionOptions{MaxConcurrency: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	input, _ := model.NewResponseInput("cancel parallel pool")
	store, _ := memory.New[State](graph.JSONClone[State])

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	statusCh := make(chan graph.Result[State], 1)
	go func() {
		_, res, runErr := agent.Start(ctx, "cancel-pool", nil, input, TaskOptions{}, store, graph.Options{})
		errCh <- runErr
		statusCh <- res
	}()

	var started []string
	for len(started) < 2 {
		started = append(started, <-tl.entered)
	}
	cancel()

	runErr := <-errCh
	res := <-statusCh
	if !errors.Is(runErr, context.Canceled) || res.Status != graph.StatusCancelled {
		t.Fatalf("Start = (%v, %v), want (context.Canceled, cancelled)", runErr, res.Status)
	}
	select {
	case extra := <-tl.entered:
		t.Fatalf("unstarted call %q entered pool after cancellation", extra)
	default:
	}
}

type inputModeTool struct {
	name    string
	mu      *sync.Mutex
	events  *[]string
	entered chan string
	release chan struct{}
}

func (t *inputModeTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string"},"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *inputModeTool) IsConcurrencySafe(_ context.Context, raw json.RawMessage) bool {
	var args struct {
		Mode string `json:"mode"`
	}
	return json.Unmarshal(raw, &args) == nil && args.Mode == "read"
}

func (t *inputModeTool) Run(ctx context.Context, raw json.RawMessage) tool.Result {
	var args struct {
		Mode string `json:"mode"`
		ID   string `json:"id"`
	}
	_ = json.Unmarshal(raw, &args)
	if args.Mode == "read" && (args.ID == "r1" || args.ID == "r2") {
		t.entered <- args.ID
		select {
		case <-t.release:
		case <-ctx.Done():
			return tool.Result{Err: ctx.Err()}
		}
	}
	t.mu.Lock()
	*t.events = append(*t.events, args.ID)
	t.mu.Unlock()
	return tool.Result{Output: "ok:" + args.ID}
}

func TestAgentGraphInputAwareClassifierAndParallelPlanCommands(t *testing.T) {
	t.Run("input-aware ConcurrencySafeTool batches reads and barriers writes", func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		entered := make(chan string, 4)
		release := make(chan struct{})
		tl := &inputModeTool{name: "rw_tool", mu: &mu, events: &events, entered: entered, release: release}
		registry, err := tool.NewRegistry(
			toolRegistration(tl, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, false),
		)
		if err != nil {
			t.Fatal(err)
		}
		_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)
		requester := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[
				{"type":"function_call","call_id":"1","name":"rw_tool","arguments":"{\"mode\":\"read\",\"id\":\"r1\"}"},
				{"type":"function_call","call_id":"2","name":"rw_tool","arguments":"{\"mode\":\"read\",\"id\":\"r2\"}"},
				{"type":"function_call","call_id":"3","name":"rw_tool","arguments":"{\"mode\":\"write\",\"id\":\"w1\"}"},
				{"type":"function_call","call_id":"4","name":"rw_tool","arguments":"{\"mode\":\"read\",\"id\":\"r3\"}"}
			]}`),
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`),
		}}
		agent, err := NewWithOptions(requester, registry, AgentOptions{
			ToolConcurrencySafe:   registry.IsConcurrencySafeCall,
			CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
		})
		if err != nil {
			t.Fatal(err)
		}
		input, _ := model.NewResponseInput("input-aware parallel")
		store, _ := memory.New[State](graph.JSONClone[State])
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, _, runErr := agent.Start(ctx, "input-aware", nil, input, TaskOptions{}, store, graph.Options{})
			errCh <- runErr
		}()
		for i := 0; i < 2; i++ {
			select {
			case <-entered:
			case runErr := <-errCh:
				t.Fatalf("unexpected early return: %v", runErr)
			case <-ctx.Done():
				t.Fatal("timed out waiting for r1 and r2 to overlap")
			}
		}
		mu.Lock()
		if len(events) != 0 {
			mu.Unlock()
			t.Fatalf("write/trailing executed before parallel read barrier released: %v", events)
		}
		mu.Unlock()
		close(release)
		if runErr := <-errCh; runErr != nil {
			t.Fatalf("Start: %v", runErr)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 4 || events[2] != "w1" || events[3] != "r3" {
			t.Fatalf("execution order = %v, want [r1/r2 concurrent, w1, r3]", events)
		}
	})

	t.Run("Plan mode executes sibling non-background commands concurrently", func(t *testing.T) {
		ws := t.TempDir()
		cmdEntered := make(chan string, 2)
		cmdRelease := make(chan struct{})
		exec := &barrierCommandExecutor{entered: cmdEntered, release: cmdRelease}
		registry, err := tool.NewDefaultRegistry(ws, tool.RegistryOptions{CommandExecutor: exec})
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		_ = registry.SetPermissionMode(tool.PermissionModeAuto)
		requester := &scriptedRequester{responses: []*model.Response{
			mustDecodeResponse(t, `{"status":"completed","output":[
				{"type":"function_call","call_id":"cmd1","name":"command","arguments":"{\"command\":\"git status\"}"},
				{"type":"function_call","call_id":"cmd2","name":"command","arguments":"{\"command\":\"git diff\"}"}
			]}`),
			mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"inspected"}]}]}`),
		}}
		agent, err := NewWithOptions(requester, registry, AgentOptions{
			ToolConcurrencySafe:   registry.IsConcurrencySafeCall,
			CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
		})
		if err != nil {
			t.Fatal(err)
		}
		input, _ := model.NewResponseInput("plan parallel commands")
		store, _ := memory.New[State](graph.JSONClone[State])
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, _, runErr := agent.Start(ctx, "plan-parallel-cmd", nil, input, TaskOptions{PlanMode: true}, store, graph.Options{})
			errCh <- runErr
		}()
		for i := 0; i < 2; i++ {
			select {
			case <-cmdEntered:
			case runErr := <-errCh:
				t.Fatalf("unexpected error waiting for parallel Plan commands: %v", runErr)
			case <-ctx.Done():
				t.Fatal("Plan commands did not run concurrently")
			}
		}
		close(cmdRelease)
		if runErr := <-errCh; runErr != nil {
			t.Fatalf("Start: %v", runErr)
		}
	})
}

type barrierCommandExecutor struct {
	entered chan string
	release chan struct{}
}

func (e *barrierCommandExecutor) Execute(ctx context.Context, req publictool.CommandRequest) (publictool.CommandResult, error) {
	e.entered <- req.Command
	select {
	case <-e.release:
		return publictool.CommandResult{Output: "ok:" + req.Command}, nil
	case <-ctx.Done():
		return publictool.CommandResult{}, ctx.Err()
	}
}

type parallelSuspendMidTool struct {
	name      string
	waitForC2 chan struct{}
	calls     atomic.Int32
}

func (t *parallelSuspendMidTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *parallelSuspendMidTool) IsConcurrencySafe(context.Context, json.RawMessage) bool {
	return true
}

func (t *parallelSuspendMidTool) Run(ctx context.Context, _ json.RawMessage) tool.Result {
	t.calls.Add(1)
	select {
	case <-t.waitForC2:
	case <-ctx.Done():
		return tool.Result{Err: ctx.Err()}
	}
	return tool.Result{Err: &publictool.SuspendError{
		WaitID: "mid-wait",
		Kind:   "webhook",
		Reason: "pause after sibling c2 completed",
	}}
}

type countedParallelReadTool struct {
	name   string
	mu     sync.Mutex
	counts map[string]int
	onCall func(id string)
}

func (t *countedParallelReadTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (t *countedParallelReadTool) Run(_ context.Context, arguments json.RawMessage) tool.Result {
	var args struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(arguments, &args)
	t.mu.Lock()
	if t.counts == nil {
		t.counts = map[string]int{}
	}
	t.counts[args.ID]++
	t.mu.Unlock()
	if t.onCall != nil {
		t.onCall(args.ID)
	}
	return tool.Result{Output: "ok:" + args.ID}
}

func TestParallelBatchCachesCompletedLaterSiblingsAcrossMidBatchSuspend(t *testing.T) {
	c2Done := make(chan struct{})
	var c2Once sync.Once
	readTool := &countedParallelReadTool{
		name: "read_item",
		onCall: func(id string) {
			if id == "c2" {
				c2Once.Do(func() { close(c2Done) })
			}
		},
	}
	midTool := &parallelSuspendMidTool{name: "suspend_mid", waitForC2: c2Done}
	registry, err := tool.NewRegistry(
		toolRegistration(readTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
		toolRegistration(midTool, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true),
	)
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)

	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"call_0","name":"read_item","arguments":"{\"id\":\"c0\"}"},
			{"type":"function_call","call_id":"call_1","name":"suspend_mid","arguments":"{}"},
			{"type":"function_call","call_id":"call_2","name":"read_item","arguments":"{\"id\":\"c2\"}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"all done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ToolConcurrencySafe:   registry.IsConcurrencySafeCall,
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	input, _ := model.NewResponseInput("run batch with mid suspend")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exec, waitRes, err := agent.Start(ctx, "mid-batch-suspend", nil, input, TaskOptions{}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if waitRes.Status != graph.StatusWaiting {
		t.Fatalf("status = %v, want StatusWaiting", waitRes.Status)
	}
	pending := exec.Pending()
	if len(pending) != 1 || pending[0].Continuation != ExternalWaitContinuation {
		t.Fatalf("pending = %#v, want ExternalWaitContinuation", pending)
	}

	cp, err := exec.Checkpoint()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(ExternalWaitResponse{WaitID: "mid-wait", Output: "resumed:c1"})
	if err != nil {
		t.Fatal(err)
	}
	_, resumed, err := agent.Resume(ctx, cp, []graph.ResumeInput{{
		InvocationID: pending[0].InvocationID,
		CallID:       pending[0].CallID,
		Payload:      payload,
	}}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if resumed.Status != graph.StatusCompleted {
		t.Fatalf("resumed status = %v, want completed", resumed.Status)
	}

	readTool.mu.Lock()
	c0Calls := readTool.counts["c0"]
	c2Calls := readTool.counts["c2"]
	readTool.mu.Unlock()
	if c0Calls != 1 || c2Calls != 1 || midTool.calls.Load() != 1 {
		t.Fatalf("execution counts c0=%d c1=%d c2=%d, want 1/1/1 (c2 must not re-run)", c0Calls, midTool.calls.Load(), c2Calls)
	}

	var outputs []string
	for _, item := range requester.requests[1].Input.Items {
		if out, ok := item.(model.InputFunctionCallOutput); ok && out.Output.Text != nil {
			outputs = append(outputs, out.CallID+"="+*out.Output.Text)
		}
	}
	want := "call_0=ok:c0,call_1=resumed:c1,call_2=ok:c2"
	if strings.Join(outputs, ",") != want {
		t.Fatalf("model outputs = %v, want %s", outputs, want)
	}
}

func TestParallelToolInvocationIDsMatchAcrossSerialFallbackReplay(t *testing.T) {
	registered := &namedRecordingTool{name: "read_replay"}
	registry, err := tool.NewRegistry(toolRegistration(registered, model.ToolCategory{}, model.ToolPermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	_ = registry.SetPermissionMode(tool.PermissionModeWorkspace)

	c1Finished := make(chan struct{})
	c2Started := make(chan struct{})
	var c1Once, c2Once sync.Once
	var mu sync.Mutex
	run1IDs := map[string]string{}
	run2IDs := map[string]string{}
	phase := 1

	registry.SetToolCallController(func(ctx context.Context, call model.OutputFunctionCall, execute tool.ToolCallExecution) (model.InputFunctionCallOutput, error) {
		invID := publictool.InvocationID(ctx)
		mu.Lock()
		currentPhase := phase
		if currentPhase == 1 {
			run1IDs[call.CallID] = invID
		} else {
			run2IDs[call.CallID] = invID
		}
		mu.Unlock()
		if currentPhase == 1 && call.CallID == "call_b" {
			c2Once.Do(func() { close(c2Started) })
			<-ctx.Done()
			return model.InputFunctionCallOutput{}, ctx.Err()
		}
		out, err := execute()
		if currentPhase == 1 && call.CallID == "call_a" {
			c1Once.Do(func() { close(c1Finished) })
		}
		return out, err
	})

	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[
			{"type":"function_call","call_id":"call_a","name":"read_replay","arguments":"{}"},
			{"type":"function_call","call_id":"call_b","name":"read_replay","arguments":"{}"}
		]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	parallelAgent, err := NewWithOptions(requester, registry, AgentOptions{
		ToolConcurrencySafe:   registry.IsConcurrencySafeCall,
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, _ := memory.New[State](graph.JSONClone[State])
	input, _ := model.NewResponseInput("cancel parallel batch and replay serially")
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		_, _, runErr := parallelAgent.Start(ctx, "parallel-to-serial-replay", nil, input, TaskOptions{}, store, graph.Options{})
		doneCh <- runErr
	}()
	<-c1Finished
	<-c2Started
	cancel()
	if runErr := <-doneCh; !errors.Is(runErr, context.Canceled) {
		t.Fatalf("parallel run err = %v, want context.Canceled", runErr)
	}

	mu.Lock()
	phase = 2
	mu.Unlock()

	serialAgent, err := NewWithOptions(requester, registry, AgentOptions{
		ToolConcurrencySafe:   func(context.Context, model.OutputFunctionCall) bool { return false },
		CurrentPermissionMode: func() string { return string(registry.PermissionMode()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, recovered, err := serialAgent.Recover(context.Background(), "parallel-to-serial-replay", nil, store, graph.Options{})
	if err != nil || recovered.Status != graph.StatusCompleted {
		t.Fatalf("Recover = %#v, err=%v", recovered, err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, callID := range []string{"call_a", "call_b"} {
		if run1IDs[callID] == "" || run1IDs[callID] != run2IDs[callID] {
			t.Fatalf("InvocationID mismatch across parallel->serial replay for %s: run1=%q run2=%q", callID, run1IDs[callID], run2IDs[callID])
		}
	}
	if run1IDs["call_a"] == run1IDs["call_b"] {
		t.Fatalf("parallel calls shared identical InvocationID %q", run1IDs["call_a"])
	}
}
