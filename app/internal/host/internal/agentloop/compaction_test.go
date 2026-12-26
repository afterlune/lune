package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

func TestAutomaticCompactionSummarizesOldToolOutputAndKeepsTranscript(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	largeResult := strings.Repeat("old-tool-result ", 3000)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old request")},
		model.UnknownInputItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call-old","name":"read_file","arguments":"{}"}`)},
		model.InputFunctionCallOutput{Status: "completed", CallID: "call-old", Output: model.NewToolOutputParts(
			model.OutputText{Text: largeResult}, model.InputImage{ImageURL: "data:image/png;base64,AA=="},
		)},
	)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"call-old read the requested file; preserve the image reference."}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "vendor", Protocol: "anthropic-messages", Model: "claude-test"})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("continue the task")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-clear-tool-output", history, history, input,
		TaskOptions{ContextWindow: 40000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.12},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("model requests = %d, want one summary and one task request", len(requester.requests))
	}
	summaryRequestJSON, err := json.Marshal(requester.requests[0].Input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(summaryRequestJSON), "call-old") || !strings.Contains(string(summaryRequestJSON), largeResult) {
		t.Fatalf("summary request did not receive the original tool result: %s", summaryRequestJSON)
	}
	requestJSON, err := json.Marshal(requester.requests[1].Input)
	if err != nil {
		t.Fatal(err)
	}
	var compactedInput model.ResponseInput
	if err := json.Unmarshal(requestJSON, &compactedInput); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requestJSON), largeResult) {
		t.Fatal("compacted model context still contains the large tool output")
	}
	if !strings.Contains(string(requestJSON), "call-old read the requested file") {
		t.Fatal("compacted model context lost the tool-result summary")
	}
	transcriptJSON, err := json.Marshal(result.Final.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(transcriptJSON), largeResult) {
		t.Fatal("canonical transcript lost the original tool output")
	}
}

func TestAutomaticCompactionSummarizesOlderHistoryWhenToolClearingIsInsufficient(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	older := strings.Repeat("project requirement ", 1000)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("initial request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(older)},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("previous follow-up")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("previous answer")},
	)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"The user is continuing the established project task."}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "anthropic", Protocol: "anthropic-messages", Model: "claude-test"})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("continue with the next change")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-summary", history, history, input,
		TaskOptions{PersonalInstructions: "retain my preference", ContextWindow: 40000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.12},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("model requests = %d, want one summary and one task request", len(requester.requests))
	}
	if strings.Count(string(mustMarshal(t, requester.requests[1].Input)), "retain my preference") != 1 {
		t.Fatal("compaction must preserve user guidance once")
	}
	if !strings.Contains(string(mustMarshal(t, requester.requests[0].Input)), "handoff summary") {
		t.Fatalf("summary directive missing from the compaction input: %s", mustMarshal(t, requester.requests[0].Input))
	}
	for i, request := range requester.requests {
		if request.Instructions != "" {
			t.Errorf("compaction or task request %d: unexpected default instructions %q", i+1, request.Instructions)
		}
	}
	contextJSON, err := json.Marshal(result.Final.History)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contextJSON), older) || !strings.Contains(string(contextJSON), "established project task") {
		t.Fatalf("model context was not summarized correctly: %s", contextJSON)
	}
	transcriptJSON, err := json.Marshal(result.Final.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(transcriptJSON), older) || !strings.Contains(string(transcriptJSON), "continue with the next change") {
		t.Fatal("automatic compaction changed the canonical transcript")
	}
}

func TestResponsesServerCompactionKeepsOpaqueStateOutOfTranscript(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("earlier user turn")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("old provider context must be pruned")},
	)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"compaction","id":"cmp-1","encrypted_content":"opaque-context"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ID: "lead", Profile: "openai", Provider: "openai", Protocol: "responses",
		ServerCompaction: true, Model: "gpt-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("long task")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-server", history, history, input,
		TaskOptions{ContextWindow: 2100, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 1 || len(requester.requests[0].ContextManagement) != 1 || requester.requests[0].ContextManagement[0].CompactThreshold != 1600 {
		t.Fatalf("server compaction request = %#v", requester.requests)
	}
	modelContext, err := json.Marshal(result.Final.History)
	if err != nil {
		t.Fatal(err)
	}
	transcript, err := json.Marshal(result.Final.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(modelContext), "opaque-context") || strings.Contains(string(transcript), "opaque-context") {
		t.Fatalf("opaque compaction state was not isolated: model=%s transcript=%s", modelContext, transcript)
	}
	if strings.Contains(string(modelContext), "old provider context") || !strings.Contains(string(transcript), "old provider context") {
		t.Fatalf("latest server state did not prune only the model context: model=%s transcript=%s", modelContext, transcript)
	}
}

func TestCanonicalTranscriptOmitsProviderSpecificOutputItems(t *testing.T) {
	transcript, err := appendTranscriptOutput(model.ResponseInput{}, []model.ResponseOutputItem{
		model.OutputReasoning{
			Content:          []model.ReasoningText{{Text: "private provider reasoning"}},
			EncryptedContent: "encrypted-reasoning-state",
			Signature:        "provider-signature",
		},
		model.OutputCompaction{EncryptedContent: "opaque-compaction-state"},
		model.OutputCustomToolCall{CallID: "custom-1", Name: "vendor_custom", Input: "{}"},
		model.UnknownOutputItem{Raw: json.RawMessage(`{"type":"web_search_call","id":"search-1"}`)},
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "portable answer"}}},
		model.OutputFunctionCall{CallID: "call-1", Name: "read_file", Arguments: `{"path":"a.go"}`},
	})
	if err != nil {
		t.Fatalf("appendTranscriptOutput: %v", err)
	}
	encoded, err := json.Marshal(transcript)
	if err != nil {
		t.Fatal(err)
	}
	for _, providerState := range []string{
		"private provider reasoning", "encrypted-reasoning-state", "provider-signature",
		"opaque-compaction-state", "vendor_custom", "web_search_call",
	} {
		if strings.Contains(string(encoded), providerState) {
			t.Errorf("canonical transcript contains non-portable output %q: %s", providerState, encoded)
		}
	}
	for _, portable := range []string{"portable answer", "read_file", "call-1"} {
		if !strings.Contains(string(encoded), portable) {
			t.Errorf("canonical transcript dropped portable output %q: %s", portable, encoded)
		}
	}
}

func TestResponsesServerCompactionFallsBackWhenThresholdIsBelowEndpointMinimum(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ID: "lead", Profile: "openai", Provider: "openai", Protocol: "responses",
		ServerCompaction: true, Model: "gpt-test",
		CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) },
	})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-small-threshold", nil, nil,
		model.NewResponseInputText("short task"),
		TaskOptions{ContextWindow: 1200, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8},
		store, Options{})
	if err != nil || result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("StartWithTranscript result=%#v error=%v", result, err)
	}
	if len(requester.requests) != 1 || len(requester.requests[0].ContextManagement) != 0 {
		t.Fatalf("server compaction request = %#v, want local fallback", requester.requests)
	}
	if !result.Final.ServerCompactionFallback {
		t.Fatal("task did not retain local fallback for an unsupported server threshold")
	}
	if len(events) == 0 || events[0].Stage != "fallback" || events[0].Threshold != 880 {
		t.Fatalf("fallback events = %#v", events)
	}
}

type contextManagementRejectRequester struct {
	inner    *scriptedRequester
	requests []model.ModelRequest
}

func (r *contextManagementRejectRequester) CreateResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	r.requests = append(r.requests, request)
	if len(request.ContextManagement) > 0 {
		return nil, errors.New("provider rejected context_management as an unsupported parameter")
	}
	return r.inner.CreateResponse(ctx, request)
}

func TestResponsesServerCompactionFallsBackOnlyWhenEndpointRejectsCapability(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	old := strings.Repeat("preserved project decision ", 35)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("initial request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(old)},
	)
	requester := &contextManagementRejectRequester{inner: &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"summary retains the key decision"}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}}
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ID: "lead", Profile: "openai", Provider: "openai", Protocol: "responses",
		ServerCompaction: true, Model: "gpt-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("continue the work")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-fallback", history, history, input,
		TaskOptions{ContextWindow: 1700, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 2 || len(requester.requests[0].ContextManagement) != 1 || len(requester.requests[1].ContextManagement) != 0 {
		t.Fatalf("requests after capability fallback = %#v", requester.requests)
	}
	if !result.Final.ServerCompactionFallback {
		t.Fatal("task did not retain endpoint fallback for later model requests")
	}
}

func TestResponsesServerCompactionBelowThresholdEmitsNoCompactionEvents(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"normal response"}]}],"usage":{"input_tokens":500,"output_tokens":10}}`),
	}}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ID: "lead", Profile: "openai", Provider: "openai", Protocol: "responses",
		ServerCompaction: true, Model: "gpt-test",
		CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) },
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("a simple question")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "server-compact-below-threshold", nil, nil, input,
		TaskOptions{ContextWindow: 100_000, ReserveOutputTokens: 1000, AutoCompact: true, AutoCompactThreshold: 0.8},
		store, Options{})
	if err != nil || result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if len(requester.requests) != 1 || len(requester.requests[0].ContextManagement) != 1 {
		t.Fatalf("expected 1 request with context_management threshold, got %#v", requester.requests)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 compaction events when below threshold, got: %#v", events)
	}
}

type failFirstRequester struct {
	inner *scriptedRequester
	err   error
	calls int
}

func (r *failFirstRequester) CreateResponse(ctx context.Context, request model.ModelRequest) (*model.ModelResponse, error) {
	r.calls++
	if r.calls == 1 {
		return nil, r.err
	}
	return r.inner.CreateResponse(ctx, request)
}

func TestAutomaticCompactionFailureLeavesBothHistoriesUnchanged(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	large := strings.Repeat("old context ", 1000)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(large)},
	)
	requester := &failFirstRequester{
		inner: &scriptedRequester{},
		err:   errors.New("summary provider unavailable"),
	}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "anthropic", Protocol: "anthropic-messages", Model: "claude-test"})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("new request")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-failure", history, history, input,
		TaskOptions{ContextWindow: 1000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	final := result.Final
	if final.TaskError == "" || !strings.Contains(final.TaskError, "summary provider unavailable") {
		t.Fatalf("task error = %q", final.TaskError)
	}
	if !strings.Contains(string(mustMarshal(t, final.History)), large) || !strings.Contains(string(mustMarshal(t, final.Transcript)), large) {
		t.Fatal("failed compaction partially changed model context or transcript")
	}
}

func TestAutomaticCompactionWithoutContextWindowSkipsAndSignalsOnce(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`),
	}}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{
		ID: "lead", Profile: "main", Provider: "vendor", Protocol: "responses",
		CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) },
	})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("hello")
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-unknown-window", nil, nil, input,
		TaskOptions{AutoCompact: true, AutoCompactThreshold: 0.8}, store, Options{})
	if err != nil || result.Status != StatusCompleted {
		t.Fatalf("StartWithTranscript result=%#v error=%v", result, err)
	}
	if len(requester.requests) != 1 || len(requester.requests[0].ContextManagement) != 0 {
		t.Fatalf("request with unknown window = %#v", requester.requests)
	}
	if len(events) != 1 || events[0].Stage != "skipped" || events[0].Error == nil || !strings.Contains(events[0].Error.Error(), "contextWindow is unset") {
		t.Fatalf("compaction events = %#v", events)
	}
}

func TestAutomaticCompactionCancellationLeavesResumableUnmodifiedContext(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	old := strings.Repeat("preserve this context ", 1000)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("initial request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(old)},
	)
	requester := &cancelOnceRequester{started: make(chan struct{})}
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "anthropic", Protocol: "anthropic-messages", Model: "claude-test"})
	if err != nil {
		t.Fatal(err)
	}
	input := model.NewResponseInputText("new user request")
	store := newTestStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type runResult struct {
		result Result
		err    error
	}
	finished := make(chan runResult, 1)
	go func() {
		result, err := agent.StartWithTranscript(ctx, "auto-compact-cancel", history, history, input,
			TaskOptions{ContextWindow: 1000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8},
			store, Options{})
		finished <- runResult{result: result, err: err}
	}()
	<-requester.started
	cancel()
	completed := <-finished
	if !errors.Is(completed.err, context.Canceled) {
		t.Fatalf("StartWithTranscript error = %v, want cancellation", completed.err)
	}
	checkpoint, err := store.Load(context.Background(), "auto-compact-cancel")
	if err != nil || checkpoint.Completed {
		t.Fatalf("pending checkpoint: %v", err)
	}
	state := checkpoint.State
	if !strings.Contains(string(mustMarshal(t, state.History)), old) || strings.Contains(string(mustMarshal(t, state.History)), "Earlier conversation summary") {
		t.Fatal("cancelled compaction partially replaced the model context")
	}
	if !strings.Contains(string(mustMarshal(t, state.Transcript)), "new user request") {
		t.Fatal("checkpoint lost the current user request")
	}
}

func TestPlanLocalCompactionRetainsRecentTurns(t *testing.T) {
	var items []model.InputItem
	for index := 0; index < 6; index++ {
		items = append(items,
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("user turn")},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail ", 400))},
		)
	}
	request := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
	plan, err := planLocalCompaction(request, 6000, 6000, 0)
	if err != nil {
		t.Fatalf("planLocalCompaction: %v", err)
	}
	if plan.turns == 0 || len(plan.head) == 0 {
		t.Fatalf("expected a compactable head, got turns=%d head=%d", plan.turns, len(plan.head))
	}
	if plan.turns >= 6 {
		t.Fatalf("retained tail is the whole history: turns=%d", plan.turns)
	}
	firstTail, ok := plan.tail[0].(model.InputMessage)
	if !ok || firstTail.Role != model.RoleUser {
		t.Fatalf("retained tail does not start at a user turn: %#v", plan.tail[0])
	}
}

func TestPlanLocalCompactionTailBudgetUsesCurrentInputSize(t *testing.T) {
	var items []model.InputItem
	for turn := 0; turn < 40; turn++ {
		items = append(items,
			model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("request")},
			model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail ", 500))},
		)
	}
	request := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
	before := modelruntime.EstimateInputTokens(request)
	plan, err := planLocalCompaction(request, 1_600_000, 2_000_000, before)
	if err != nil {
		t.Fatalf("planLocalCompaction: %v", err)
	}
	if plan.tailTok >= before/2 {
		t.Fatalf("retained tail is %d/%d tokens despite a much larger model window", plan.tailTok, before)
	}
}

func TestLocalCompactionSummarizesLargeRecentToolOutputsByCallID(t *testing.T) {
	largeResult := strings.Repeat("tool-output-data ", 8000)
	request := model.ModelRequest{Model: "test-model", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("initial request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("prior detail ", 3000))},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("inspect the command result")},
		model.InputFunctionCall{CallID: "call-large", Name: "command", Arguments: `{"cmd":"inspect"}`},
		model.InputFunctionCallOutput{ID: "output-large", Status: "completed", CallID: "call-large", Output: model.NewToolOutputText(largeResult)},
	)}
	before := modelruntime.EstimateInputTokens(request)
	var summaryRequests int
	result, err := CompactHistory(context.Background(), request, CompactionOptions{
		ContextWindow: before * 4, Ratio: 0.8, Force: true, Reason: "manual",
	}, func(_ context.Context, summaryRequest model.ModelRequest) (string, error) {
		summaryRequests++
		encoded := string(mustMarshal(t, summaryRequest.Input))
		if !strings.Contains(encoded, largeResult) || !strings.Contains(encoded, "call-large") {
			t.Fatal("summary request did not receive the original tool call and output")
		}
		if !strings.Contains(encoded, "tool_results") || !strings.Contains(encoded, "call-large") {
			t.Fatal("summary request did not request per-call result summaries")
		}
		return `{"handoff":"Continue inspecting the command result.","tool_results":{"call-large":"The command found the requested entry and completed without errors."}}`, nil
	})
	if err != nil {
		t.Fatalf("CompactHistory: %v", err)
	}
	if !result.Compacted || result.Backend != "local" || result.After >= result.Before/2 {
		t.Fatalf("compaction result = %#v; want local result at or below half", result)
	}
	if summaryRequests != 1 {
		t.Fatalf("summary requests = %d, want 1", summaryRequests)
	}
	var call, output bool
	for _, item := range result.Items {
		switch value := item.(type) {
		case model.InputFunctionCall:
			call = value.CallID == "call-large"
		case model.InputFunctionCallOutput:
			if value.CallID == "call-large" {
				output = value.ID == "output-large" && value.Status == "completed" &&
					value.Output.Text != nil && strings.Contains(*value.Output.Text, "The command found the requested entry") &&
					!strings.Contains(*value.Output.Text, largeResult)
			}
		}
	}
	if !call || !output {
		t.Fatalf("compaction did not preserve the call/result pair with a concise result: %#v", result.Items)
	}
}

func TestAutomaticCompactionDoesNotClearToolOutputBeforeFailedSummary(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	largeResult := strings.Repeat("old-tool-result ", 600)
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old request")},
		model.InputFunctionCall{CallID: "call-old", Name: "command", Arguments: "{}"},
		model.InputFunctionCallOutput{Status: "completed", CallID: "call-old", Output: model.NewToolOutputText(largeResult)},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail.", 2200))},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("recent request")},
	)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}]}]}`),
	}}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "vendor", Protocol: "anthropic-messages", Model: "claude-test", CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) }})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-summary-fallback", history, history,
		model.NewResponseInputText("continue"), TaskOptions{ContextWindow: 25000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.2},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 1 {
		t.Fatalf("expected only the failed summary request, requests=%d", len(requester.requests))
	}
	if !strings.Contains(string(mustMarshal(t, requester.requests[0].Input)), largeResult) {
		t.Fatal("summary request did not receive the complete original tool output")
	}
	var failed bool
	for _, event := range events {
		if event.Stage == "failed" {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("summary failure did not emit a failure event: %#v", events)
	}
	contextJSON, err := json.Marshal(result.Final.History)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contextJSON), largeResult) {
		t.Fatalf("failed summary changed model context: %s", contextJSON)
	}
}

func TestAutomaticCompactionUsesMeasuredInputTokens(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("old answer")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("recent request")},
	)
	requester := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Earlier work summary."}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}]}]}`),
	}}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "vendor", Protocol: "anthropic-messages", Model: "claude-test", CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) }})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	// The local estimate is far below the threshold; only the provider-measured
	// size from the previous request crosses it.
	previous := State{Provider: "vendor", Protocol: "anthropic-messages"}
	last, _ := traceRequest(previous, model.ModelRequest{Model: "claude-test", Input: history, Tools: []model.ResponseTool{}}, "previous", agent.permissionMode(previous))
	last.InputTokens = 3500
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-measured", history, history,
		model.NewResponseInputText("continue"), TaskOptions{
			ContextWindow: 4000, ReserveOutputTokens: 100, AutoCompact: true, AutoCompactThreshold: 0.8,
			Conversation: ConversationState{LastRequest: last},
		}, store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(requester.requests) != 2 {
		t.Fatalf("measured pressure did not summarize: requests=%d", len(requester.requests))
	}
	if len(events) == 0 || events[0].Stage != "started" || events[0].BeforeTokens != 3500 {
		t.Fatalf("compaction events = %#v", events)
	}
	if result.Final.LastRequest.InputTokens != 0 {
		t.Fatalf("compaction must clear the measured input, got %d", result.Final.LastRequest.InputTokens)
	}
}

type overflowRequester struct {
	inner *scriptedRequester
	fired bool
}

func (r *overflowRequester) CreateResponse(ctx context.Context, request model.ResponseRequest) (*model.Response, error) {
	if !r.fired {
		r.fired = true
		return nil, &model.RequestError{Category: model.ErrorContextWindow, Code: "context_length_exceeded"}
	}
	return r.inner.CreateResponse(ctx, request)
}

func TestContextOverflowCompactsAndRetriesOnce(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	history := model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("old request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("detail.", 800))},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("recent request")},
	)
	scripted := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Overflow summary."}]}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}]}`),
	}}
	requester := &overflowRequester{inner: scripted}
	var events []ContextCompactionEvent
	agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "main", Provider: "vendor", Protocol: "anthropic-messages", Model: "claude-test", CompactionObserver: func(event ContextCompactionEvent) { events = append(events, event) }})
	if err != nil {
		t.Fatal(err)
	}
	store := newTestStore()
	result, err := agent.StartWithTranscript(context.Background(), "auto-compact-overflow", history, history,
		model.NewResponseInputText("continue"), TaskOptions{ContextWindow: 4000, ReserveOutputTokens: 100, AutoCompact: false},
		store, Options{})
	if err != nil {
		t.Fatalf("StartWithTranscript: %v", err)
	}
	if result.Status != StatusCompleted || result.Final == nil {
		t.Fatalf("result = %#v", result)
	}
	if len(scripted.requests) != 2 {
		t.Fatalf("expected a summary and a retried request, requests=%d", len(scripted.requests))
	}
	var started, completed bool
	for _, event := range events {
		if event.Reason == "overflow" && event.Stage == "started" {
			started = true
		}
		if event.Reason == "overflow" && event.Stage == "completed" {
			completed = true
		}
	}
	if !started || !completed {
		t.Fatalf("overflow compaction events = %#v", events)
	}
}

func TestSingleTurnLongToolLoopCompactsCleanlyWithoutOrphanedCalls(t *testing.T) {
	items := []model.InputItem{
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect all 20 files and summarize.")},
	}
	chunk := strings.Repeat("file content line ", 120) // ~480 tokens per step (< 4096)
	for i := 0; i < 20; i++ {
		callID := fmt.Sprintf("call-%02d", i)
		items = append(items,
			model.InputFunctionCall{CallID: callID, Name: "read_file", Arguments: `{"path":"a.go"}`},
			model.InputFunctionCallOutput{Status: "completed", CallID: callID, Output: model.NewToolOutputText(chunk)},
		)
	}
	request := model.ModelRequest{Model: "test-model", Input: model.NewResponseInputItems(items...)}
	before := modelruntime.EstimateInputTokens(request)

	result, err := CompactHistory(context.Background(), request, CompactionOptions{
		ContextWindow: before + 500, ReserveOutputTokens: 100, Ratio: 0.8,
	}, func(_ context.Context, _ model.ModelRequest) (string, error) {
		return "Completed reading files 00-18 cleanly; ready for final step.", nil
	})
	if err != nil {
		t.Fatalf("CompactHistory failed on single-turn loop: %v", err)
	}
	if !result.Compacted || result.After >= result.Before/2 {
		t.Fatalf("unexpected compaction result: %#v", result)
	}
	firstMsg, ok := result.Items[0].(model.InputMessage)
	if !ok || firstMsg.Role != model.RoleUser {
		t.Fatalf("first item after single-turn compaction = %#v, want original user message", result.Items[0])
	}
	openCalls := make(map[string]bool)
	for _, item := range result.Items {
		switch value := item.(type) {
		case model.InputFunctionCall:
			openCalls[value.CallID] = true
		case model.InputFunctionCallOutput:
			if !openCalls[value.CallID] {
				t.Fatalf("orphaned tool output %q in compacted result", value.CallID)
			}
			delete(openCalls, value.CallID)
		}
	}
	if len(openCalls) != 0 {
		t.Fatalf("orphaned tool calls remained after compaction: %v", openCalls)
	}
}

func TestSingleTurnImageToolOutputCompactsWhenExceeded(t *testing.T) {
	request := model.ModelRequest{Model: "test-model", Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("Inspect screenshot")},
		model.InputFunctionCall{CallID: "call-img", Name: "read_file", Arguments: `{"path":"screen.png"}`},
		model.InputFunctionCallOutput{
			ID: "out-img", Status: "completed", CallID: "call-img",
			Output: model.NewToolOutputParts(
				model.InputText{Text: "Loaded png"},
				model.InputImage{ImageURL: "data:image/png;base64,AAAA"},
				model.InputImage{ImageURL: "data:image/png;base64,BBBB"},
			),
		},
	)}
	before := modelruntime.EstimateInputTokens(request)
	if before < 2048 {
		t.Fatalf("estimated tokens for two images = %d, want >= 2048", before)
	}
	result, err := CompactHistory(context.Background(), request, CompactionOptions{
		ContextWindow: before*3 + 8192, ReserveOutputTokens: 100, Ratio: 0.8, Force: true, Reason: "manual",
	}, func(_ context.Context, _ model.ModelRequest) (string, error) {
		return `{"handoff":"Image inspected.","tool_results":{"call-img":"Login screen showing an enabled Sign In button."}}`, nil
	})
	if err != nil {
		t.Fatalf("CompactHistory failed on multimodal tool output: %v", err)
	}
	if !result.Compacted || result.After >= result.Before {
		t.Fatalf("multimodal compaction failed to shrink context: %#v", result)
	}
}

func TestCompactionFallbackRequiresRejectedOption(t *testing.T) {
	for _, failure := range []*model.RequestError{
		{StatusCode: 401, Category: model.ErrorAuthentication},
		{StatusCode: 429, Category: model.ErrorRateLimit},
		{StatusCode: 400, Category: model.ErrorQuota},
		{StatusCode: 503, Category: model.ErrorUnavailable},
	} {
		failure.Parameter = "context_management"
		if compactOptionUnsupported(failure) {
			t.Fatalf("unexpected fallback for %v", failure)
		}
	}
	if !compactOptionUnsupported(&model.RequestError{StatusCode: 400, Category: model.ErrorInvalidRequest, Parameter: "context_management"}) {
		t.Fatal("missing unsupported option fallback")
	}
}

func TestSummaryBatchesAcrossModelWindows(t *testing.T) {
	var items []model.InputItem
	for i := 0; i < 201; i++ {
		items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("instruction")})
		for j := i; j < 441; j += 201 {
			id := fmt.Sprint(j)
			items = append(items, model.InputFunctionCall{CallID: id, Name: "command", Arguments: "{}"}, model.InputFunctionCallOutput{CallID: id, Output: model.NewToolOutputText(strings.Repeat("test ", 650))})
		}
	}
	count, calls := 0, 0
	send := func(ctx context.Context, r model.ModelRequest) (string, error) {
		if modelruntime.EstimateInputTokens(r) > 272000-8192 {
			t.Fatal("over budget")
		}
		if count > 0 && !strings.Contains(string(mustMarshal(t, r.Input)), "handoff-marker") {
			t.Fatal("missing prior handoff")
		}
		open := map[string]struct{}{}
		for _, item := range r.Input.Items {
			if v, ok := item.(model.InputFunctionCallOutput); ok {
				if _, exists := open[v.CallID]; !exists {
					t.Fatal("orphan output")
				}
				calls++
			}
			id, output := modelruntime.ToolBoundary(item)
			if output {
				delete(open, id)
			} else if id != "" {
				open[id] = struct{}{}
			}
		}
		if len(open) != 0 {
			t.Fatal("unmatched calls")
		}
		count++
		return "handoff-marker", nil
	}
	_, err := summarizeBatches(context.Background(), model.ModelRequest{}, items, CompactionOptions{ContextWindow: 272000}, nil, send)
	if err != nil || count < 2 || calls != 441 {
		t.Fatalf("batches=%d calls=%d err=%v", count, calls, err)
	}
	_, err = summarizeBatches(context.Background(), model.ModelRequest{}, items[2:3], CompactionOptions{ContextWindow: 272000}, nil, send)
	if err == nil {
		t.Fatal("orphan output accepted")
	}
}

func TestSmallerWindowPreflight(t *testing.T) {
	for _, auto := range []bool{true, false} {
		registry, err := tool.NewRegistry()
		if err != nil {
			t.Fatal(err)
		}
		defer registry.Close()
		items := []model.InputItem{}
		for i := 0; i < 8; i++ {
			items = append(items, model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("keep this decision")}, model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(strings.Repeat("long history ", 1500))})
		}
		history := model.NewResponseInputItems(items...)
		requester := &scriptedRequester{responses: []*model.Response{subagentTextResponse("first handoff"), subagentTextResponse("second handoff"), subagentTextResponse("third handoff"), subagentTextResponse("fourth handoff"), subagentTextResponse("done")}}
		agent, err := NewWithOptions(requester, registry, AgentOptions{ID: "lead", Profile: "new", Provider: "mock", Protocol: "responses", ServerCompaction: true, Model: "small"})
		if err != nil {
			t.Fatal(err)
		}
		store := newTestStore()
		result, err := agent.StartWithTranscript(context.Background(), "switch", history, history, model.NewResponseInputText("new question"), TaskOptions{ContextWindow: 24000, ReserveOutputTokens: 1000, AutoCompact: auto}, store, Options{})
		if err != nil || result.Final == nil {
			t.Fatalf("result: %v", err)
		}
		if !auto {
			if len(requester.requests) != 0 || result.Final.TaskError == "" {
				t.Fatal("oversize dispatch without compaction")
			}
			continue
		}
		if len(requester.requests) < 2 || result.Final.TaskError != "" {
			t.Fatalf("requests=%d error=%s", len(requester.requests), result.Final.TaskError)
		}
		for _, r := range requester.requests {
			if modelruntime.EstimateInputTokens(r) > 23000 {
				t.Fatal("oversized request reached provider")
			}
		}
		if !strings.Contains(string(mustMarshal(t, requester.requests[len(requester.requests)-1].Input)), "new question") {
			t.Fatal("latest input lost")
		}
	}
}

func BenchmarkContextCompaction(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			items := make([]model.InputItem, n)
			for i := range items {
				role := model.RoleUser
				if i%2 != 0 {
					role = model.RoleAssistant
				}
				items[i] = model.InputMessage{Role: role, Content: model.NewMessageText("deterministic code review fixture")}
			}
			req := model.ModelRequest{Input: model.NewResponseInputItems(items...)}
			b.ReportAllocs()
			b.ResetTimer()
			var requests int
			for range b.N {
				result, err := CompactHistory(b.Context(), req, CompactionOptions{ContextWindow: 32768, Force: true, Reason: "manual"}, func(context.Context, model.ModelRequest) (string, error) {
					requests++
					return "Reviewed the fixtures.", nil
				})
				if err != nil || !result.Compacted || len(req.Input.Items) != n {
					b.Fatal("bad compaction", err)
				}
			}
			b.ReportMetric(float64(requests)/float64(b.N), "requests/op")
		})
	}
}

func TestSummaryTargetsReferToOneExchange(t *testing.T) {
	large := strings.Repeat("evidence ", 2400)
	call := model.InputFunctionCall{CallID: "same", Name: "read_file", Arguments: "{}"}
	out := func(text string) model.InputFunctionCallOutput {
		return model.InputFunctionCallOutput{CallID: call.CallID, Output: model.NewToolOutputText(text)}
	}
	req := model.ModelRequest{Input: model.NewResponseInputItems(
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("past")},
		call, out("earlier"),
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("current")},
		model.UnknownInputItem{Raw: mustMarshal(t, call)}, out("first "+large),
		call, out("second "+large),
		call, out("latest"),
	)}
	before := string(mustMarshal(t, req))
	requests := 0
	result, err := CompactHistory(t.Context(), req, CompactionOptions{Force: true, ContextWindow: 65536}, func(_ context.Context, r model.ModelRequest) (string, error) {
		requests++
		var seen []string
		for _, item := range r.Input.Items {
			if output, ok := item.(model.InputFunctionCallOutput); ok {
				seen = append(seen, *output.Output.Text)
			}
		}
		if len(seen) != 1 {
			t.Fatalf("ambiguous batch with %d outputs", len(seen))
		}
		switch seen[0] {
		case "earlier", "latest":
			if strings.Contains(requestContextText(r), "tool_results") {
				t.Fatal("asked for a short result")
			}
			return "carry forward", nil
		case "first " + large:
			return `{"handoff":"older reads","tool_results":{"same":"first evidence"}}`, nil
		case "second " + large:
			return `{"handoff":"newer read","tool_results":{"same":"second evidence"}}`, nil
		}
		return "", errors.New("unexpected batch")
	})
	if err != nil || !result.Compacted || requests != 4 {
		t.Fatalf("compacted=%v requests=%d err=%v", result.Compacted, requests, err)
	}
	var got []string
	for _, item := range result.Items {
		if out, ok := item.(model.InputFunctionCallOutput); ok {
			if out.CallID != "same" {
				t.Fatal("changed provider identity")
			}
			got = append(got, *out.Output.Text)
		}
	}
	if strings.Join(got, "/") != "[Tool result summary]\nfirst evidence/[Tool result summary]\nsecond evidence/latest" || string(mustMarshal(t, req)) != before {
		t.Fatalf("changed original or substituted an unrelated result: %.200q", got)
	}
}

func TestSummaryRejectsUnrequestedOrIncompleteEvidence(t *testing.T) {
	text := model.OutputMessage{Content: []model.OutputContentPart{model.OutputText{Text: "partial"}}}
	for _, r := range []*model.ModelResponse{
		{Status: "completed", IncompleteDetails: &model.IncompleteDetails{Reason: "max_output_tokens"}, Output: []model.ResponseOutputItem{text}},
		{Status: "completed", Output: []model.ResponseOutputItem{model.OutputMessage{Status: "incomplete", Content: text.Content}}},
		{Status: "completed", Output: []model.ResponseOutputItem{text, model.OutputMessage{Content: []model.OutputContentPart{model.UnknownOutputContentPart{Raw: json.RawMessage(`{"type":"refusal"}`)}}}}},
	} {
		if _, err := SummaryText(r); err == nil {
			t.Fatal("invalid partial summary accepted")
		}
	}
	if _, err := decodeCompactionSummary(`{"handoff":"x","tool_results":{"other":"forged"}}`, []string{"allowed"}); err == nil {
		t.Fatal("unrequested key accepted")
	}
	s, err := decodeCompactionSummary(`{"handoff":"x","tool_results":{"allowed":""}}`, []string{"allowed"})
	if err != nil || len(s.ToolResults) != 0 {
		t.Fatal("missing summary should leave output intact")
	}
	items := []model.InputItem{model.InputFunctionCall{CallID: "x"}, model.InputFunctionCall{CallID: "x"}, model.InputFunctionCallOutput{CallID: "x"}}
	if _, err = summarizeBatches(t.Context(), model.ModelRequest{}, items, CompactionOptions{}, nil, nil); err == nil {
		t.Fatal("duplicate open ID was not rejected")
	}
}

func TestSummaryCutsIgnoreUnrequestedRepeats(t *testing.T) {
	var items []model.InputItem
	for range 100 {
		items = append(items, model.InputFunctionCall{CallID: "a"}, model.InputFunctionCallOutput{CallID: "a"})
	}
	items = append(items, model.InputFunctionCall{CallID: "b"}, model.InputFunctionCall{CallID: "a"}, model.InputFunctionCallOutput{CallID: "a"}, model.InputFunctionCallOutput{CallID: "b"})
	_, boundaries, err := summaryCuts(items, []summaryTarget{{index: 202, id: "a"}})
	if err != nil || fmt.Sprint(boundaries) != "[200 204]" {
		t.Fatal(boundaries, err)
	}
}

func TestIntraTurnCompactionNeverSeparatesNativeContinuation(t *testing.T) {
	items := []model.InputItem{
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("continue")},
		model.InputFunctionCall{CallID: "a", Name: "read"},
		model.InputFunctionCallOutput{CallID: "a", Output: model.NewToolOutputText("first")},
		model.ProviderContext{Protocol: "gemini-native", ItemCount: 2, Payload: json.RawMessage(`{}`)},
		model.InputReasoning{ID: "thinking"},
		model.InputFunctionCall{CallID: "b", Name: "read"},
		model.InputFunctionCallOutput{CallID: "b", Output: model.NewToolOutputText(strings.Repeat("x", 4000))},
	}
	prefix, head, tail, ok := planIntraTurnSplit(items, 0, 1)
	if !ok || len(prefix) != 1 || len(head) != 2 || len(tail) != 4 {
		t.Fatalf("split native group: %d,%d,%d", len(prefix), len(head), len(tail))
	}
	if _, _, err := summaryCuts(tail[:1], nil); err == nil {
		t.Fatal("accepted truncated native item group")
	}
}
