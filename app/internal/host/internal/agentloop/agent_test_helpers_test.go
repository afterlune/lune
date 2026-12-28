package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type scriptedRequester struct {
	responses         []*model.Response
	requests          []model.ResponseRequest
	next              int
	cacheCapabilities model.PromptCacheCapabilities
}

func (r *scriptedRequester) PromptCacheCapabilities(string) model.PromptCacheCapabilities {
	return r.cacheCapabilities
}

func (r *scriptedRequester) CreateResponse(_ context.Context, request model.ResponseRequest) (*model.Response, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	var saved model.ResponseRequest
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return nil, err
	}
	if request.PromptCache != nil {
		hint := *request.PromptCache
		saved.PromptCache = &hint
	}
	r.requests = append(r.requests, saved)
	if r.next >= len(r.responses) {
		return nil, errors.New("no scripted response left")
	}
	response := r.responses[r.next]
	r.next++
	return response, nil
}

type recordingTool struct{ calls int }

func (recordingTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:        "read_file",
		Description: "Read a workspace file.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (t *recordingTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls++
	return tool.Result{Output: "file contents"}
}

type namedRecordingTool struct {
	name  string
	calls int
}

func (t *namedRecordingTool) Definition() model.FunctionTool {
	return model.FunctionTool{
		Name:        t.name,
		Description: "A test tool.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`),
	}
}

func (t *namedRecordingTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls++
	return tool.Result{Output: t.name + " completed"}
}

func toolRegistration(registeredTool tool.Tool, category modelruntime.ToolCategory, permissionClass publictool.PermissionClass, readOnly bool) tool.ToolRegistration {
	return tool.ToolRegistration{
		Tool: registeredTool,
		Metadata: modelruntime.ToolMetadata{
			Category: category, PermissionClass: permissionClass, ReadOnly: readOnly,
		},
	}
}

func decodeResponse(raw string) (*model.Response, error) {
	var response model.Response
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func mustDecodeResponse(t *testing.T, raw string) *model.Response {
	t.Helper()
	response, err := decodeResponse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func subagentTextResponse(text string) *model.Response {
	return &model.Response{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: text}}},
	}}
}

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func streamRegistry(t *testing.T) *tool.Registry {
	t.Helper()
	reg, err := tool.NewRegistry(toolRegistration(&recordingTool{}, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	return reg
}

func streamReadCall(callID string) model.OutputFunctionCall {
	return model.OutputFunctionCall{CallID: callID, Name: "read_file", Arguments: "{}"}
}

func newTestStore() Checkpoints { return Checkpoints{Store: memory.NewSessionStore()} }
func cloneJSON(s State) (State, error) {
	raw, err := json.Marshal(s)
	var result State
	if err == nil {
		err = json.Unmarshal(raw, &result)
	}
	return result, err
}

func newTestAgent(requester Requester, tools modelruntime.ToolExecutor) (*Agent, error) {
	return NewWithOptions(requester, tools, AgentOptions{
		ID: "lead", Name: "Lead",
	})
}

func (a *Agent) startTestTurn(ctx context.Context, runID string, history, input *model.ResponseInput, taskOptions TaskOptions, store Checkpoints, options Options) (Result, error) {
	return a.StartWithTranscript(ctx, runID, history, history, input, taskOptions, store, options)
}
