package agentgraph

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint/memory"
)

func TestAgentGraphResponseTextReachesMainRequestsAndSkipsSubagentsAndCompaction(t *testing.T) {
	registry, err := tool.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	subReq := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"worker ok"}]}]}`),
	}}
	team := &nestedTeamExecutor{
		profiles: map[string]model.ModelProfile{
			"lead": {Provider: "provider-a", Model: "lead-model"},
			"sub":  {Provider: "provider-a", Model: "sub-model"},
		},
		requesters: map[string]Requester{
			"lead/worker": subReq,
		},
	}
	leadReq := &scriptedRequester{responses: []*model.Response{
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"function_call","call_id":"team-1","name":"delegate_team","arguments":"{\"tasks\":[{\"id\":\"worker\",\"model\":\"sub\",\"task\":\"subtask\"}]}"}]}`),
		mustDecodeResponse(t, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"answer\":\"done\"}"}]}]}`),
	}}
	agent, err := NewWithOptions(leadReq, registry, AgentOptions{
		ID:        "lead",
		Name:      "Lead",
		Profile:   "lead",
		Provider:  "provider-a",
		Model:     "lead-model",
		Team:      team,
		Execution: ExecutionOptions{MaxTeamChildrenPerAgent: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	strict := true
	schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)
	wantText := &model.ResponseText{
		Format: model.ResponseTextFormat{
			Type:   model.TextFormatJSONSchema,
			Name:   "answer_payload",
			Schema: schema,
			Strict: &strict,
		},
	}
	input, err := model.NewResponseInput("produce structured output")
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.New[State](graph.JSONClone[State])
	if err != nil {
		t.Fatal(err)
	}
	_, result, err := agent.Start(context.Background(), "structured-main", nil, input, TaskOptions{
		ResponseText: wantText,
	}, store, graph.Options{})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if result.Status != graph.StatusCompleted {
		t.Fatalf("status = %v, want completed", result.Status)
	}
	if len(leadReq.requests) != 2 {
		t.Fatalf("lead requests = %d, want 2", len(leadReq.requests))
	}
	for i, req := range leadReq.requests {
		if req.Text == nil || req.Text.Format.Type != model.TextFormatJSONSchema || req.Text.Format.Name != "answer_payload" {
			t.Fatalf("lead request[%d].Text = %#v, want json_schema answer_payload", i, req.Text)
		}
		if req.Text.Format.Strict == nil || !*req.Text.Format.Strict {
			t.Fatalf("lead request[%d].Text.Strict = %v, want true", i, req.Text.Format.Strict)
		}
		if strings.TrimSpace(string(req.Text.Format.Schema)) != string(schema) {
			t.Fatalf("lead request[%d].Text.Schema = %s, want %s", i, req.Text.Format.Schema, schema)
		}
	}
	if len(subReq.requests) != 1 {
		t.Fatalf("subagent requests = %d, want 1", len(subReq.requests))
	}
	if subReq.requests[0].Text != nil {
		t.Fatalf("subagent request.Text = %#v, want nil (main structured output must not leak to worker branches)", subReq.requests[0].Text)
	}

	var summaryReq model.ModelRequest
	older := strings.Repeat("project requirement ", 1000)
	historyItems := []model.InputItem{
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("initial request")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText(older)},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("previous follow-up")},
		model.InputMessage{Role: model.RoleAssistant, Content: model.NewMessageText("previous answer")},
		model.InputMessage{Role: model.RoleUser, Content: model.NewMessageText("continue")},
	}
	compacted, err := CompactHistory(context.Background(), model.ModelRequest{
		Model:        "lead-model",
		Instructions: "sys",
		Input:        model.NewResponseInputItems(historyItems...),
		Text:         wantText,
	}, CompactionOptions{
		ContextWindow:       40000,
		ReserveOutputTokens: 100,
		Force:               true,
		Reason:              "manual",
	}, func(_ context.Context, req model.ModelRequest) (string, error) {
		summaryReq = req
		return "handoff summary", nil
	})
	if err != nil {
		t.Fatalf("CompactHistory: %v", err)
	}
	if !compacted.Compacted {
		t.Fatal("expected CompactHistory to compact")
	}
	if summaryReq.Text != nil {
		t.Fatalf("compaction summaryReq.Text = %#v, want nil", summaryReq.Text)
	}
}
