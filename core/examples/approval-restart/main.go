// Command approval-restart demonstrates a durable approval across two processes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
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

// The receipt carries IDs between demo commands. Core owns the persisted wait.
type receipt struct {
	SessionID   string
	ExecutionID string
	ApprovalID  string
}

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "start" && os.Args[1] != "resume") {
		fmt.Fprintln(os.Stderr, "usage: approval-restart start|resume DEMO_DIRECTORY")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(mode, dir string) (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	receiptPath := filepath.Join(dir, "receipt.json")
	var saved receipt
	if mode == "resume" {
		data, err := os.ReadFile(receiptPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			return err
		}
	}
	echo := &echoTool{}
	project := core.DefaultProjectConfig()
	client, err := core.New(core.Config{
		Workspace: dir, StateDir: filepath.Join(dir, "state"), ProjectConfig: &project,
		Memory: core.MemoryConfig{Disabled: true},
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
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = errors.Join(err, client.Shutdown(closeCtx))
	}()

	if mode == "start" {
		return start(ctx, client, receiptPath, echo)
	}
	return resume(ctx, client, saved, echo)
}

func start(ctx context.Context, client *core.Core, path string, echo *echoTool) error {
	if _, found, err := client.LatestSession(ctx); err != nil {
		return err
	} else if found {
		return errors.New("use a fresh demo directory for start")
	}
	session, err := client.CreateSession(ctx, json.RawMessage("null"))
	if err != nil {
		return err
	}
	runtime, err := client.OpenSessionRuntime(ctx, session.ID)
	if err != nil {
		return err
	}
	input, err := core.NewTaskInput("Call the demo echo tool.")
	if err != nil {
		return err
	}
	turn, err := runtime.SubmitTurn(ctx, core.TurnRequest{
		Input: input, PermissionMode: core.PermissionWorkspace,
	}, core.StartIfIdle)
	if err != nil {
		return err
	}
	// Read the persisted request so the first process exits after the graph has saved its wait.
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		approval, err := pendingApproval(ctx, runtime)
		if err != nil {
			return err
		}
		if approval != nil {
			if echo.calls.Load() != 0 {
				return errors.New("tool ran before approval")
			}
			data, err := json.Marshal(receipt{session.ID, turn.ExecutionID, approval.ID})
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				return err
			}
			fmt.Printf("Waiting for approval %s\nTool calls: 0\n", approval.ID)
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for approval: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func resume(ctx context.Context, client *core.Core, saved receipt, echo *echoTool) error {
	runtime, err := client.OpenSessionRuntime(ctx, saved.SessionID)
	if err != nil {
		return err
	}
	approval, err := pendingApproval(ctx, runtime)
	if err != nil {
		return err
	}
	if approval == nil || approval.ID != saved.ApprovalID {
		return errors.New("the original approval is not pending")
	}
	if echo.calls.Load() != 0 {
		return errors.New("tool ran before approval")
	}
	fmt.Printf("Recovered approval %s\n", approval.ID)
	if err := runtime.ResolveApprovalDecision(ctx, approval.ID, tool.ApprovalAllowOnce); err != nil {
		return err
	}
	result, err := runtime.WaitTurn(ctx, saved.ExecutionID)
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

func pendingApproval(ctx context.Context, runtime *core.SessionRuntime) (*core.ApprovalRequest, error) {
	pending, err := runtime.PendingRequests(ctx)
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
