package core

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/afterlune/lune/app/internal/host/internal/agentloop"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) instructions() InstructionProvider {
	if c == nil || c.extensions == nil {
		return nil
	}
	p, _ := c.extensions.instructions.Get()
	return p
}

func (c *Core) initialProjectInstructionsForTask(ctx context.Context, sessionID, executionID string) ([]agentloop.ProjectInstruction, error) {
	provider := c.instructions()
	if provider == nil {
		return nil, nil
	}
	return provider.LoadInstructions(ctx, agentloop.InstructionLoadRequest{
		SessionID:   sessionID,
		ExecutionID: executionID,
		AgentID:     "lead",
	})
}

func (c *Core) projectInstructionsForTask(ctx context.Context, state agentloop.State) ([]agentloop.ProjectInstruction, error) {
	provider := c.instructions()
	if provider == nil {
		return slices.Clone(state.ProjectInstructions), nil
	}
	identity := publictool.CallIdentityFromContext(ctx)
	return provider.LoadInstructions(ctx, agentloop.InstructionLoadRequest{
		SessionID:   identity.SessionID,
		ExecutionID: state.ExecutionID,
		AgentID:     state.AgentID,
		Existing:    slices.Clone(state.ProjectInstructions),
	})
}

func (c *Core) projectInstructionsForTool(ctx context.Context, state agentloop.State, call model.OutputFunctionCall) ([]agentloop.ProjectInstruction, error) {
	provider := c.instructions()
	if provider == nil {
		return slices.Clone(state.ProjectInstructions), nil
	}
	identity := publictool.CallIdentityFromContext(ctx)
	return provider.LoadInstructions(ctx, agentloop.InstructionLoadRequest{
		SessionID:   identity.SessionID,
		ExecutionID: state.ExecutionID,
		AgentID:     state.AgentID,
		ToolName:    call.Name,
		ToolArgs:    json.RawMessage(call.Arguments),
		Existing:    slices.Clone(state.ProjectInstructions),
	})
}
