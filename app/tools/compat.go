package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/toolchains"
)

func functionDefinition(name, description, schema string) model.FunctionTool {
	strict := true
	return model.FunctionTool{
		Name:        name,
		Description: description,
		Parameters:  json.RawMessage(schema),
		Strict:      &strict,
	}
}

func ApprovedPathGrantFromContext(ctx context.Context) (publictool.PathGrant, bool) {
	return publictool.ApprovedPathGrantFromContext(ctx)
}

func PathGrantAllows(grants []publictool.PathGrant, requested publictool.PathGrant) bool {
	return publictool.PathGrantAllows(grants, requested)
}

type Tool = publictool.Tool
type Result = publictool.Result
type ToolRegistration = publictool.Registration

type PermissionMode string

const (
	PermissionModeReadOnly   PermissionMode = "read-only"
	PermissionModeWorkspace  PermissionMode = "workspace"
	PermissionModeFullAccess PermissionMode = "full-access"
)

func ReadOnlyShellFromContext(ctx context.Context) bool {
	return publictool.ReadOnlyShell(ctx) || PermissionModeFromContext(ctx) == PermissionModeReadOnly
}

func WithReadOnlyShell(ctx context.Context, enabled bool) context.Context {
	return publictool.WithReadOnlyShell(ctx, enabled)
}

func PermissionModeFromContext(ctx context.Context) PermissionMode {
	return PermissionMode(publictool.PermissionModeFromContext(ctx))
}

func WithPermissionMode(ctx context.Context, mode string) context.Context {
	return publictool.WithPermissionMode(ctx, mode)
}

func decodeArguments(raw json.RawMessage, target any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("tool arguments are required")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errors.New("tool arguments must contain a single JSON object")
	}
	return nil
}

// NormalizeCommandToolchainPaths resolves and deduplicates host toolchain
// directories. Filesystem roots cannot be granted as toolchains.
func NormalizeCommandToolchainPaths(paths []string) ([]string, error) {
	return toolchains.NormalizePaths(paths)
}
