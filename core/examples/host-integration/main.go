// Command host-integration embeds Core and registers a host-owned tool.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/tool"
)

const (
	toolName = "project_summary"
	callID   = "project-summary-1"
)

type projectSummary struct{}

func (projectSummary) Definition() tool.Definition {
	return tool.Definition{
		Name:        toolName,
		Description: "Return a short summary supplied by the host application.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

func (projectSummary) Run(context.Context, json.RawMessage) tool.Result {
	return tool.Result{Output: "Lune Docs is a sample project."}
}

type demoProvider struct{}

func (demoProvider) Name() string { return "demo" }

func (demoProvider) CreateResponse(_ context.Context, request model.ModelRequest, _ model.ModelProfile) (*model.ModelResponse, error) {
	if request.Input != nil {
		for _, item := range request.Input.Items {
			output, ok := item.(model.InputFunctionCallOutput)
			if !ok || output.CallID != callID {
				continue
			}
			if output.Output.Text == nil {
				return nil, errors.New("expected a text result from the host tool")
			}
			return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
				model.OutputMessage{
					Role:    model.RoleAssistant,
					Content: []model.OutputContentPart{model.OutputText{Text: "Host tool returned: " + *output.Output.Text}},
				},
			}}, nil
		}
	}
	return &model.ModelResponse{Status: "completed", Output: []model.ResponseOutputItem{
		model.OutputFunctionCall{CallID: callID, Name: toolName, Arguments: "{}"},
	}}, nil
}

func (p demoProvider) StreamResponse(ctx context.Context, request model.ModelRequest, profile model.ModelProfile, emit func(model.ModelStreamEvent) error) (*model.ModelResponse, error) {
	response, err := p.CreateResponse(ctx, request, profile)
	if err == nil && emit != nil {
		err = emit(model.ModelStreamEvent{Type: model.ModelStreamCompleted, Response: response})
	}
	return response, err
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	workspace, err := os.MkdirTemp("", "lune-host-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workspace)

	// The host registers a provider and tool before it opens a session.
	project := core.DefaultProjectConfig()
	client, err := core.New(core.Config{
		Workspace: workspace, ProjectConfig: &project,
		Memory: core.MemoryConfig{Disabled: true},
		Logger: slog.New(slog.DiscardHandler),
		ModelConfig: &model.Config{
			Providers:      map[string]model.ProviderConfig{"demo": {}},
			Profiles:       map[string]model.ModelProfile{"main": {Provider: "demo", Model: "demo"}},
			DefaultProfile: "main",
		},
		ModelProviders: map[string]model.Provider{"demo": demoProvider{}},
		Tools: []tool.Registration{{
			Tool: projectSummary{},
			Metadata: tool.Metadata{
				Category:        tool.Category{Name: "example", Description: "Host example tools"},
				PermissionClass: tool.PermissionWorkspaceRead,
				ReadOnly:        true,
				AlwaysVisible:   true,
			},
		}},
	})
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = errors.Join(err, client.Shutdown(closeCtx))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := client.SetPermissionMode(core.PermissionReadOnly); err != nil {
		return err
	}
	session, err := client.CreateSession(ctx, nil)
	if err != nil {
		return err
	}
	input, err := core.NewTaskInput("Use the project summary tool.")
	if err != nil {
		return err
	}
	result, err := client.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil {
		return err
	}
	if result.Status != core.TaskCompleted {
		return fmt.Errorf("task ended with status %s", result.Status)
	}

	var response model.ModelResponse
	if err := json.Unmarshal(result.Response, &response); err != nil {
		return err
	}
	for _, item := range response.Output {
		if message, ok := item.(model.OutputMessage); ok {
			for _, content := range message.Content {
				if output, ok := content.(model.OutputText); ok {
					fmt.Println(output.Text)
					return nil
				}
			}
		}
	}
	return errors.New("task completed without a text response")
}
