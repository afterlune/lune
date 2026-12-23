// Package instructions implements AGENTS.md workspace instruction discovery
// as an externalized core.InstructionProvider.
package instructions

import (
	"context"
	"slices"

	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/extensions/coding/tools"
)

// Provider discovers AGENTS.md files inside a coding Toolset's pinned workspace root.
type Provider struct {
	Toolset *tools.Toolset
}

// NewProvider returns an InstructionProvider backed by toolset.
func NewProvider(toolset *tools.Toolset) *Provider {
	return &Provider{Toolset: toolset}
}

func (p *Provider) LoadInstructions(ctx context.Context, req core.InstructionLoadRequest) ([]core.ProjectInstruction, error) {
	if p == nil || p.Toolset == nil {
		return slices.Clone(req.Existing), nil
	}
	existing := make([]tools.ProjectInstructionFile, len(req.Existing))
	for i, ins := range req.Existing {
		existing[i] = tools.ProjectInstructionFile{Path: ins.Path, Content: ins.Content}
	}
	dirs := []string{"."}
	if req.ToolName != "" {
		scoped, relevant, err := p.Toolset.InstructionDirectoriesForCall(ctx, req.ToolName, req.ToolArgs)
		if err != nil {
			return nil, err
		}
		if !relevant {
			return slices.Clone(req.Existing), nil
		}
		dirs = append(dirs, scoped...)
	}
	loaded, err := p.Toolset.LoadProjectInstructions(ctx, existing, dirs)
	if err != nil {
		return nil, err
	}
	out := make([]core.ProjectInstruction, len(loaded))
	for i, f := range loaded {
		out[i] = core.ProjectInstruction{Path: f.Path, Content: f.Content}
	}
	return out, nil
}
