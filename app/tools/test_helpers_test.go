package tools

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type RegistryOptions = ToolsetOptions

type testRegistry struct {
	*Toolset
	mode PermissionMode
}

func NewDefaultRegistry(workspace string, opts ...RegistryOptions) (*testRegistry, error) {
	var o ToolsetOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	o.Workspace = workspace
	ts, err := NewToolset(o)
	if err != nil {
		return nil, err
	}
	return &testRegistry{Toolset: ts, mode: PermissionModeWorkspace}, nil
}

func (r *testRegistry) Close() error {
	return r.Toolset.Close(context.Background())
}

func (r *testRegistry) SetPermissionMode(mode PermissionMode) error {
	r.mode = mode
	return nil
}

func (r *testRegistry) Run(ctx context.Context, name string, args json.RawMessage) Result {
	if r.mode == PermissionModeReadOnly && name != "command" {
		for _, reg := range r.Toolset.Registrations() {
			if reg.Tool != nil && reg.Tool.Definition().Name == name && !reg.Metadata.ReadOnly {
				return Result{Err: errors.New("tool is denied in read-only mode")}
			}
		}
	}
	if publictool.PermissionModeFromContext(ctx) == "" && r.mode != "" {
		ctx = WithPermissionMode(ctx, string(r.mode))
	}
	return r.Toolset.Run(ctx, name, args)
}

func (r *testRegistry) Definitions() []model.FunctionTool {
	regs := r.Toolset.Registrations()
	defs := make([]model.FunctionTool, 0, len(regs))
	for _, reg := range regs {
		if reg.Tool != nil {
			defs = append(defs, reg.Tool.Definition())
		}
	}
	return defs
}

func (r *testRegistry) DefinitionsForCategory(category string) []model.FunctionTool {
	regs := r.Toolset.Registrations()
	var defs []model.FunctionTool
	for _, reg := range regs {
		if reg.Tool != nil && reg.Metadata.Category.Name == category {
			defs = append(defs, reg.Tool.Definition())
		}
	}
	return defs
}

func (r *testRegistry) InstructionDirectoriesForCall(ctx context.Context, name string, args json.RawMessage) ([]string, bool, error) {
	r.mu.RLock()
	t := r.tools[name]
	r.mu.RUnlock()
	scoped, ok := t.(InstructionScopedTool)
	if !ok {
		return nil, false, nil
	}
	return scoped.InstructionDirectories(ctx, r.Toolset, args)
}

func (r *testRegistry) ToolMetadata(name string) (publictool.Metadata, bool) {
	for _, reg := range r.Toolset.Registrations() {
		if reg.Tool != nil && reg.Tool.Definition().Name == name {
			return reg.Metadata, true
		}
	}
	return publictool.Metadata{}, false
}
