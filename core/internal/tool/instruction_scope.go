package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	MaxProjectInstructionBytes      = 32 << 10
	MaxProjectInstructionTotalBytes = 64 << 10
)

// ProjectInstructionFile is one AGENTS.md instruction file discovered for a workspace path.
type ProjectInstructionFile struct {
	Path    string
	Content string
}

// CleanProjectInstructionPath validates and cleans a workspace-relative instruction path.
func CleanProjectInstructionPath(value string, allowDot bool) (string, error) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if cleaned == "" || strings.HasPrefix(cleaned, "/") || filepath.IsAbs(cleaned) || strings.ContainsRune(cleaned, '\x00') {
		return "", fmt.Errorf("invalid project instruction path %q", value)
	}
	if strings.Contains(cleaned, ":") {
		return "", fmt.Errorf("invalid project instruction path %q", value)
	}
	rel := filepath.ToSlash(filepath.Clean(cleaned))
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("project instruction path %q escapes workspace", value)
	}
	if rel == "." && !allowDot {
		return "", fmt.Errorf("invalid project instruction path %q", value)
	}
	return rel, nil
}

// InstructionDirectoriesForCall is a stub until ext/coding/instructions moves out in Phase 2.3b.
func (r *Registry) InstructionDirectoriesForCall(_ context.Context, _ string, _ json.RawMessage) ([]string, bool, error) {
	if r == nil {
		return nil, false, errors.New("tool registry is nil")
	}
	return nil, false, nil
}

// ReadProjectInstructionChain is a stub until ext/coding/instructions moves out in Phase 2.3b.
func (r *Registry) ReadProjectInstructionChain(_ context.Context, _ []string) ([]ProjectInstructionFile, error) {
	return nil, nil
}

// LoadProjectInstructions is a stub until ext/coding/instructions moves out in Phase 2.3b.
func (r *Registry) LoadProjectInstructions(_ context.Context, existing []ProjectInstructionFile, _ []string) ([]ProjectInstructionFile, error) {
	return existing, nil
}
