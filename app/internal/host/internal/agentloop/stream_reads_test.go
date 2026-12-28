package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/afterlune/lune/app/internal/host/internal/tool"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

type singleReadStream struct{}

func (singleReadStream) StreamResponse(_ context.Context, _ model.ModelRequest, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	call := streamReadCall("read")
	index := 0
	if err := emit(model.ModelStreamEvent{Type: model.ModelStreamToolCompleted, OutputIndex: &index, ToolCall: &call}); err != nil {
		return nil, err
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{call}}, nil
}

type panicAvailabilityTool struct{ recordingTool }

func (*panicAvailabilityTool) Available(context.Context) bool { panic("private callback detail") }

func TestStreamPreflightPanicIsContained(t *testing.T) {
	reg, err := tool.NewRegistry(toolRegistration(&panicAvailabilityTool{}, modelruntime.ToolCategory{}, publictool.PermissionWorkspaceRead, true))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	a, err := NewWithOptions(&scriptedRequester{}, reg, AgentOptions{ToolConcurrencySafe: reg.IsConcurrencySafeCall})
	if err != nil {
		t.Fatal(err)
	}
	s := State{VisibleTools: []string{"read_file"}, PermissionOverride: "full-access"}
	r := readStream{stream: singleReadStream{}, agent: a, state: s}
	resp, err := r.StreamResponse(t.Context(), model.ModelRequest{}, nil)
	if err == nil || !strings.Contains(err.Error(), "preflight panicked") || strings.Contains(err.Error(), "private") || resp != nil {
		t.Fatalf("unexpected stream result: %v, %v", resp, err)
	}

	// A replayed ID must not even reach availability checks before the final response.
	r.state.SeenCallIDs = map[string]bool{"read": true}
	resp, err = r.StreamResponse(t.Context(), model.ModelRequest{}, nil)
	if err != nil || len(r.outputs) != 0 {
		t.Fatalf("started speculative replay: %v", err)
	}
	step, err := a.handleModelResponse(t.Context(), r.state, model.ModelRequest{}, resp, s.VisibleTools, 0, false)
	if err != nil || !step.Completed || !strings.Contains(step.State.TaskError, "duplicate") {
		t.Fatalf("duplicate accepted: %v %v", err, step.State.TaskError)
	}
}
