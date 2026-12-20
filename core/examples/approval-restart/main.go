// Command approval-restart demonstrates durable approval recovery across two
// Core instances sharing the zero-dependency in-memory storage adapters.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	"github.com/afterlune/lune/core/tool"
)

const toolName = "demo_echo"
const callID = "demo-call"

type demoModel struct{}

func (demoModel) Name() string { return "demo" }

func (demoModel) CreateResponse(_ context.Context, req model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if req.Input != nil {
		for _, item := range req.Input.Items {
			if output, ok := item.(model.InputFunctionCallOutput); ok && output.CallID == callID {
				return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
					model.OutputMessage{Role: model.RoleAssistant, Content: []model.OutputContentPart{
						model.OutputText{Text: "echo completed after approval"},
					}},
				}}, nil
			}
		}
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputFunctionCall{CallID: callID, Name: toolName, Arguments: "{}"},
	}}, nil
}

func (p demoModel) StreamResponse(ctx context.Context, req model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, req, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response})
	}
	return response, err
}

type echoTool struct{ calls atomic.Int32 }

func (*echoTool) Definition() tool.Definition {
	return tool.Definition{
		Name: toolName, Description: "Return a fixed message without performing any I/O.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (t *echoTool) Run(context.Context, json.RawMessage) tool.Result {
	t.calls.Add(1)
	return tool.Result{Output: "echo"}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newDemoCore(dir string, sessions *storageMemory.SessionStore, graphs *storageMemory.GraphStore, echo *echoTool) (*core.Core, error) {
	project := core.DefaultProjectConfig()
	return core.New(core.Config{
		Workspace: dir, StateDir: dir, ProjectConfig: &project,
		SessionStore: sessions, GraphStore: graphs,
		Logger: slog.New(slog.DiscardHandler),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"demo": {}},
			Profiles:       map[string]model.ModelProfile{"main": {Provider: "demo", Model: "demo"}},
			DefaultProfile: "main",
		},
		ModelProviders: map[string]model.Provider{"demo": demoModel{}},
		Tools: []tool.Registration{{Tool: echo, Metadata: tool.Metadata{
			Category: tool.Category{Name: "demo", Description: "Approval demo tools"},
			// Network-class tools need approval in workspace mode. This tool performs no I/O.
			PermissionClass: tool.PermissionNetwork, AlwaysVisible: true,
		}}},
	})
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir, err := os.MkdirTemp("", "lune-approval-restart-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	sessions := storageMemory.NewSessionStore()
	graphs := storageMemory.NewGraphStore()
	echo := &echoTool{}

	client1, err := newDemoCore(dir, sessions, graphs, echo)
	if err != nil {
		return err
	}
	session, err := client1.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		_ = client1.Shutdown(ctx)
		return err
	}
	rt1, err := client1.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		_ = client1.Shutdown(ctx)
		return err
	}
	input, err := core.NewTaskInput("Call the demo echo tool.")
	if err != nil {
		_ = client1.Shutdown(ctx)
		return err
	}
	turn, err := rt1.SubmitTurn(ctx, core.TurnRequest{
		Input: input, PermissionMode: core.PermissionWorkspace,
	}, core.StartIfIdle)
	if err != nil {
		_ = client1.Shutdown(ctx)
		return err
	}
	approval, err := waitPendingApproval(ctx, rt1)
	if err != nil {
		_ = client1.Shutdown(ctx)
		return err
	}
	if echo.calls.Load() != 0 {
		_ = client1.Shutdown(ctx)
		return errors.New("tool ran before approval")
	}
	fmt.Printf("Waiting for approval %s\nTool calls: 0\n", approval.ID)
	if err := client1.Shutdown(ctx); err != nil {
		return err
	}

	client2, err := newDemoCore(dir, sessions, graphs, echo)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = client2.Shutdown(closeCtx)
	}()
	rt2, err := client2.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		return err
	}
	recovered, err := pendingApproval(ctx, rt2)
	if err != nil {
		return err
	}
	if recovered == nil || recovered.ID != approval.ID {
		return errors.New("the original approval is not pending")
	}
	if echo.calls.Load() != 0 {
		return errors.New("tool ran before approval")
	}
	fmt.Printf("Recovered approval %s\n", recovered.ID)
	if err := rt2.ResolveApprovalDecision(ctx, recovered.ID, tool.ApprovalAllowOnce); err != nil {
		return err
	}
	result, err := rt2.WaitTurn(ctx, turn.ExecutionID)
	if err != nil {
		return err
	}
	if result.Status != core.TaskCompleted || echo.calls.Load() != 1 {
		return fmt.Errorf("expected completed task with one tool call, got %s with %d", result.Status, echo.calls.Load())
	}
	fmt.Println("Tool calls: 1")
	fmt.Println("Task: completed")
	return nil
}

func waitPendingApproval(ctx context.Context, rt *core.SessionRuntime) (*core.ApprovalRequest, error) {
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		approval, err := pendingApproval(ctx, rt)
		if err != nil {
			return nil, err
		}
		if approval != nil {
			return approval, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for approval: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func pendingApproval(ctx context.Context, rt *core.SessionRuntime) (*core.ApprovalRequest, error) {
	pending, err := rt.PendingRequests(ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range pending {
		if item.Kind == core.PendingApproval && item.Approval != nil && item.Approval.Tool == toolName {
			return item.Approval, nil
		}
	}
	return nil, nil
}
