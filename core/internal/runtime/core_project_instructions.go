package runtime

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	maxProjectInstructionBytes      = tool.MaxProjectInstructionBytes
	maxProjectInstructionTotalBytes = tool.MaxProjectInstructionTotalBytes
)

func (c *Core) initialProjectInstructions(ctx context.Context) ([]agentgraph.ProjectInstruction, error) {
	return c.initialProjectInstructionsForTask(ctx, "", "")
}

func (c *Core) initialProjectInstructionsForTask(ctx context.Context, sessionID, executionID string) ([]agentgraph.ProjectInstruction, error) {
	if c != nil && c.instructionProvider != nil {
		return c.instructionProvider.LoadInstructions(ctx, agentgraph.InstructionLoadRequest{
			SessionID:   sessionID,
			ExecutionID: executionID,
			AgentID:     "lead",
		})
	}
	files, err := c.registry.LoadProjectInstructions(ctx, nil, []string{"."})
	if err != nil {
		return nil, err
	}
	return toAgentgraphInstructions(files), nil
}

func (c *Core) projectInstructionsForTask(ctx context.Context, state agentgraph.State) ([]agentgraph.ProjectInstruction, error) {
	if c != nil && c.instructionProvider != nil {
		identity := publictool.CallIdentityFromContext(ctx)
		return c.instructionProvider.LoadInstructions(ctx, agentgraph.InstructionLoadRequest{
			SessionID:   identity.SessionID,
			ExecutionID: state.ExecutionID,
			AgentID:     state.AgentID,
			TeamBranch:  state.TeamBranch,
			Existing:    slices.Clone(state.ProjectInstructions),
		})
	}
	files, err := c.registry.LoadProjectInstructions(ctx, fromAgentgraphInstructions(state.ProjectInstructions), []string{"."})
	if err != nil {
		return nil, err
	}
	return toAgentgraphInstructions(files), nil
}

func (c *Core) projectInstructionsForTool(ctx context.Context, state agentgraph.State, call model.OutputFunctionCall) ([]agentgraph.ProjectInstruction, error) {
	if c != nil && c.instructionProvider != nil {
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
	directories, relevant, err := c.registry.InstructionDirectoriesForCall(ctx, call.Name, json.RawMessage(call.Arguments))
	if err != nil || !relevant {
		return nil, err
	}
	directories = append([]string{"."}, directories...)
	files, err := c.registry.LoadProjectInstructions(ctx, fromAgentgraphInstructions(state.ProjectInstructions), directories)
	if err != nil {
		return nil, err
	}
	return toAgentgraphInstructions(files), nil
}

func toAgentgraphInstructions(files []tool.ProjectInstructionFile) []agentgraph.ProjectInstruction {
	if len(files) == 0 {
		return nil
	}
	result := make([]agentgraph.ProjectInstruction, len(files))
	for i, f := range files {
		result[i] = agentgraph.ProjectInstruction{Path: f.Path, Content: f.Content}
	}
	return result
}

func fromAgentgraphInstructions(instructions []agentgraph.ProjectInstruction) []tool.ProjectInstructionFile {
	if len(instructions) == 0 {
		return nil
	}
	result := make([]tool.ProjectInstructionFile, len(instructions))
	for i, ins := range instructions {
		result[i] = tool.ProjectInstructionFile{Path: ins.Path, Content: ins.Content}
	}
	return result
}

func cleanProjectInstructionPath(value string, allowDot bool) (string, error) {
	return tool.CleanProjectInstructionPath(value, allowDot)
}
