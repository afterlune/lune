package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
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
	for _, grant := range grants {
		if grantCovers(grant, requested) {
			return true
		}
	}
	return false
}

func grantCovers(grant, requested publictool.PathGrant) bool {
	if grant.Access != publictool.PathReadWrite && grant.Access != requested.Access {
		return false
	}
	root := filepath.Clean(grant.Path)
	candidate := filepath.Clean(requested.Path)
	if filepath.Separator == '\\' {
		if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(candidate)) {
			return false
		}
		root = strings.ToLower(root)
		candidate = strings.ToLower(candidate)
	} else if filepath.VolumeName(root) != filepath.VolumeName(candidate) {
		return false
	}
	relative, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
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
	return publictool.ReadOnlyShell(ctx) || resolvedMode(ctx) == PermissionModeReadOnly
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

func resolvedMode(ctx context.Context) PermissionMode {
	return PermissionMode(publictool.PermissionModeFromContext(ctx))
}

const outputMaxBytes = publictool.OutputMaxBytes
const commandOutputMaxBytes = publictool.OutputMaxBytes

type outputLimit struct {
	maxLines int
	maxBytes int
}

var defaultOutputLimit = outputLimit{maxBytes: outputMaxBytes}
var commandOutputLimit = outputLimit{maxBytes: commandOutputMaxBytes}

func budgetOutput(ctx context.Context, content string, limit outputLimit, keepTail bool) (string, bool) {
	return publictool.BudgetOutput(ctx, content, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func budgetManagedCommandOutput(ctx context.Context, output publictool.CommandOutput, limit outputLimit, keepTail bool) (publictool.CommandOutput, bool, int) {
	return publictool.BudgetManagedCommandOutput(ctx, output, publictool.OutputLimit{MaxLines: limit.maxLines, MaxBytes: limit.maxBytes}, keepTail)
}

func toolOutputDir() string { return publictool.ToolOutputDir() }
func toolOutputDirForContext(ctx context.Context) (string, bool) {
	return publictool.ToolOutputDirForContext(ctx)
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

// NormalizeCommandToolchainPaths resolves and deduplicates host toolchain directories.
func NormalizeCommandToolchainPaths(paths []string) ([]string, error) {
	seen := make(map[string]struct{}, len(paths))
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			return nil, fmt.Errorf("command toolchain path must not be empty")
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve command toolchain path %q: %w", path, err)
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return nil, fmt.Errorf("resolve command toolchain path %q: %w", path, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("inspect command toolchain path %q: %w", path, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("command toolchain path %q is not a directory", path)
		}
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return nil, fmt.Errorf("resolve command toolchain path %q: %w", path, err)
		}
		key := filepath.Clean(resolved)
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, resolved)
	}
	return result, nil
}
