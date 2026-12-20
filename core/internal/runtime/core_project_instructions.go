package runtime

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func (c *Core) initialProjectInstructions(ctx context.Context) ([]agentgraph.ProjectInstruction, error) {
	return c.initialProjectInstructionsForTask(ctx, "", "")
}

func (c *Core) initialProjectInstructionsForTask(ctx context.Context, sessionID, executionID string) ([]agentgraph.ProjectInstruction, error) {
	if c == nil || c.instructionProvider == nil {
		return nil, nil
	}
	return c.instructionProvider.LoadInstructions(ctx, agentgraph.InstructionLoadRequest{
		SessionID:   sessionID,
		ExecutionID: executionID,
		AgentID:     "lead",
	})
}

func (c *Core) projectInstructionsForTask(ctx context.Context, state agentgraph.State) ([]agentgraph.ProjectInstruction, error) {
	if c == nil || c.instructionProvider == nil {
		return slices.Clone(state.ProjectInstructions), nil
	}
	identity := publictool.CallIdentityFromContext(ctx)
	return c.instructionProvider.LoadInstructions(ctx, agentgraph.InstructionLoadRequest{
		SessionID:   identity.SessionID,
		ExecutionID: state.ExecutionID,
		AgentID:     state.AgentID,
		TeamBranch:  state.TeamBranch,
		Existing:    slices.Clone(state.ProjectInstructions),
	})
}

func (c *Core) projectInstructionsForTool(ctx context.Context, state agentgraph.State, call model.OutputFunctionCall) ([]agentgraph.ProjectInstruction, error) {
	if c == nil || c.instructionProvider == nil {
		return slices.Clone(state.ProjectInstructions), nil
	}
	identity := publictool.CallIdentityFromContext(ctx)
	return c.instructionProvider.LoadInstructions(ctx, agentgraph.InstructionLoadRequest{
		SessionID:   identity.SessionID,
		ExecutionID: state.ExecutionID,
		AgentID:     state.AgentID,
		TeamBranch:  state.TeamBranch,
		ToolName:    call.Name,
		ToolArgs:    json.RawMessage(call.Arguments),
		Existing:    slices.Clone(state.ProjectInstructions),
	})
}
