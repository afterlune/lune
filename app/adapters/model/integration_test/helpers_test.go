package core_test

import (
	"context"
	"encoding/json"
	"sync/atomic"

	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type hostTool struct {
	name  string
	calls atomic.Int32
}

func (t *hostTool) Definition() tool.Definition {
	return tool.Definition{Name: t.name, Parameters: json.RawMessage(`{"type":"object"}`)}
}

func (t *hostTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls.Add(1)
	return tool.Result{Output: "host tool result"}
}

type hostProvider struct {
	calls    atomic.Int32
	toolName string
}

func (*hostProvider) Name() string { return "host" }

func (p *hostProvider) CreateResponse(_ context.Context, _ model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if p.calls.Add(1) == 1 {
		name := p.toolName
		if name == "" {
			name = "host_echo"
		}
		return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
			model.OutputFunctionCall{CallID: "call", Name: name, Arguments: "{}"},
		}}, nil
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{model.OutputText{Text: "done"}}},
	}}, nil
}

func (p *hostProvider) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response})
	}
	return response, err
}
