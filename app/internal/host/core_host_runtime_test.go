package core_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	runtime "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/storage/memory"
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

func TestEmbeddedRuntimeApprovesHostToolAndReopensResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workspace, stateDir := t.TempDir(), t.TempDir()
	provider := &hostProvider{}
	config := runtime.Config{
		Workspace: workspace, StateDir: stateDir,
		SessionStore:   memory.NewSessionStore(),
		ModelProviders: map[string]model.Provider{"host": provider},
		ModelConfig: &model.Config{
			DefaultProfile: "test", Profiles: map[string]model.ModelProfile{"test": {Provider: "host", Model: "test"}},
		},
	}
	core, err := runtime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close(context.Background())
	original := &hostTool{name: "host_echo"}
	replacement := &hostTool{name: "host_echo"}
	metadata := tool.Metadata{Category: tool.Category{Name: "host", Description: "Host tools"}, PermissionClass: tool.PermissionNetwork, AlwaysVisible: true}
	register := func(tools ...*hostTool) error {
		entries := make([]tool.Registration, len(tools))
		for i, supplied := range tools {
			entries[i] = tool.Registration{Tool: supplied, Metadata: metadata}
		}
		return core.ReplaceToolGroup("host", entries)
	}
	if err := register(original); err != nil {
		t.Fatal(err)
	}
	if err := register(replacement, &hostTool{name: "host_echo"}); err == nil || !strings.Contains(err.Error(), "already registered") && !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("replace with duplicate name = %v", err)
	}
	if err := core.ReplaceToolGroup("other", []tool.Registration{{Tool: replacement, Metadata: metadata}}); err == nil {
		t.Fatal("other source replaced an existing tool")
	}
	session, err := core.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		t.Fatal(err)
	}
	live, err := core.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close(context.Background())
	events, err := live.SubscribeEvents(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	input, err := runtime.NewTaskInput("use the host tool")
	if err != nil {
		t.Fatal(err)
	}
	submission, err := live.SubmitTurn(ctx, runtime.TurnRequest{Input: input, PermissionMode: runtime.PermissionWorkspace}, runtime.StartIfIdle)
	if err != nil {
		t.Fatal(err)
	}

	var approved bool
	for event := range events {
		if event.Kind == runtime.EventApprovalRequired && event.Approval != nil {
			if original.calls.Load() != 0 {
				t.Fatal("tool ran before approval")
			}
			if err := live.ResolveApprovalDecision(ctx, event.Approval.ID, tool.ApprovalAllowOnce); err != nil {
				t.Fatal(err)
			}
			approved = true
		}
		if event.Kind == runtime.EventTaskFinished {
			break
		}
	}
	result, err := live.WaitTurn(ctx, submission.ExecutionID)
	if err != nil || result.Status != runtime.TaskCompleted || !approved {
		t.Fatalf("turn status=%s approved=%t error=%v", result.Status, approved, err)
	}
	if original.calls.Load() != 1 || replacement.calls.Load() != 0 {
		t.Fatalf("calls original=%d replacement=%d", original.calls.Load(), replacement.calls.Load())
	}
	if err := core.ReplaceToolGroup("host", nil); err != nil {
		t.Fatal(err)
	}
	if err := core.ReplaceToolGroup("other", []tool.Registration{{Tool: replacement, Metadata: metadata}}); err != nil {
		t.Fatalf("revoked tool name remains reserved: %v", err)
	}
	if err := live.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := core.Close(ctx); err != nil {
		t.Fatal(err)
	}

	reopened, err := runtime.New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	replay, err := reopened.OpenSessionRuntimeReadOnly(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Close(context.Background())
	saved, found, err := replay.GetTurnResult(ctx, submission.ExecutionID)
	if err != nil || !found || saved.Status != runtime.TaskCompleted {
		t.Fatalf("reopened result status=%s found=%t error=%v", saved.Status, found, err)
	}
	persisted, err := replay.RecentRuntimeEvents(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range persisted {
		if event.Kind == runtime.EventToolFinished && event.ExecutionID == submission.ExecutionID {
			return
		}
	}
	t.Fatal("tool completion missing from replay")
}
