package agentgraph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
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
