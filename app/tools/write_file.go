package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

const writeFileSchema = `{"type":"object","properties":{"path":{"type":"string","description":"Workspace-relative or absolute file path"},"content":{"type":"string","description":"Complete file contents to write"}},"required":["path","content"],"additionalProperties":false}`

// WriteFileTool creates or replaces a file inside the workspace.
type WriteFileTool struct {
	Workspace      string
	workspace      *workspaceIdentity
	StateDir       string
	ProtectedPaths []string
}

func (WriteFileTool) Definition() model.FunctionTool {
	return functionDefinition("write_file", "Create or replace a file with complete contents. Replacement requires a complete untruncated read_file result or full write in this task, with no intervening external changes.", writeFileSchema)
}

func (t WriteFileTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("write stopped: %w", err)}
	}
	var args struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := decodeArguments(raw, &args); err != nil {
		return Result{Err: fmt.Errorf("invalid write_file arguments: %w", err)}
	}
	if args.Content == nil {
		return Result{Err: fmt.Errorf("write_file requires content")}
	}
	content := *args.Content
	workspaceRoot, closeWorkspace, err := workspaceRootForTool(t.Workspace, t.workspace)
	if err != nil {
		return Result{Err: err}
	}
	defer closeWorkspace()
	resolved, err := resolveToolPath(workspaceRoot.Name(), args.Path, pathFile, false)
	if err != nil {
		return Result{Err: err}
	}
	protected := append(ResolveProtectedPaths(workspaceRoot.Name(), t.StateDir).FileWrite, t.ProtectedPaths...)
	if matched, ok := IsProtectedWriteTarget(resolved.absolute, protected); ok {
		return Result{Err: protectedWriteError(args.Path, matched)}
	}
	root, closeRoot, relative, err := openResolvedToolPath(ctx, workspaceRoot, resolved, publictool.PathReadWrite)
	if err != nil {
		return Result{Err: err}
	}
	defer closeRoot()
	if err := ctx.Err(); err != nil {
		return Result{Err: fmt.Errorf("write stopped: %w", err)}
	}

	m, err := beginMutation(ctx, root, relative, resolved.absolute, t.StateDir)
	if err != nil {
		return Result{Err: fmt.Errorf("prepare %q: %w", args.Path, err)}
	}
	defer m.close()
	if m.info != nil && !m.observed {
		return Result{Err: fmt.Errorf("cannot overwrite %q without a complete read_file result in this task; read the file or use edit_file", args.Path)}
	}
	var before []byte
	captured := m.info != nil && m.info.Size() <= maxDiffSourceBytes && len(content) <= maxDiffSourceBytes
	if captured {
		before, err = io.ReadAll(io.LimitReader(m.original, maxDiffSourceBytes+1))
		if err != nil {
			return Result{Err: err}
		}
	}
	m.close()
	if err := m.replace(ctx, func(destination io.Writer) error {
		return writeContextString(ctx, destination, content)
	}); err != nil {
		return Result{Err: fmt.Errorf("write %q: %w", args.Path, err)}
	}
	result := Result{Private: m.receipt(ctx, true), Output: fmt.Sprintf("Wrote %d bytes to %s", len(content), args.Path)}
	if captured {
		result.Details = fileChange(resolved.absolute, string(before), content)
	}
	return result
}

func (WriteFileTool) InstructionDirectories(ctx context.Context, r *Toolset, args json.RawMessage) ([]string, bool, error) {
	return fileInstructionDirectoriesForPath(ctx, r, args, pathFile, false)
}
