package modelruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/model"
)

// ToolCatalog is the read side of a registry used to prepare a request.
type ToolCatalog interface {
	Definitions() []model.ResponseTool
	ToolMetadata(string) (ToolMetadata, bool)
}

type ToolExecutor interface {
	ToolCatalog
	ExecuteCall(context.Context, model.OutputFunctionCall) model.InputFunctionCallOutput
}

// ToolCategory describes a group of tools that can be revealed on demand.
type ToolCategory struct {
	Name        string
	Description string
}

// ToolPermissionClass describes the effect boundary used by permission modes.
type ToolPermissionClass string

const (
	ToolPermissionSessionControl ToolPermissionClass = "session-control"
	ToolPermissionWorkspaceRead  ToolPermissionClass = "workspace-read"
	ToolPermissionWorkspaceWrite ToolPermissionClass = "workspace-write"
	ToolPermissionCommand        ToolPermissionClass = "command"
	ToolPermissionNetwork        ToolPermissionClass = "network"
)

// ToolMetadata keeps discovery, side-effect, and permission hints next to the
// tool registration that owns them. AlwaysVisible controls initial exposure,
// not authorization. An empty permission class is treated as unclassified and
// must fail closed where the active mode requires it.
type ToolMetadata struct {
	Owner           string
	Category        ToolCategory
	PermissionClass ToolPermissionClass
	ReadOnly        bool // Side-effect hint; permission decisions use PermissionClass.
	// Delegates indicates a tool that waits on child turns sharing the runtime concurrency limit.
	Delegates              bool
	AlwaysVisible          bool
	SuppressRepeatReadHint bool
	Timeout                time.Duration
}

// ToolAlwaysVisible reports whether a registered function is exposed before
// category discovery. Permission checks remain the executor's responsibility.
func ToolAlwaysVisible(executor ToolCatalog, definition model.ResponseTool) bool {
	function, ok := definition.(model.FunctionTool)
	if !ok || executor == nil {
		return false
	}
	metadata, exists := executor.ToolMetadata(function.Name)
	return exists && metadata.AlwaysVisible
}

// AlwaysVisibleDefinitions returns registered tools that bypass category
// discovery while preserving their registered order.
func AlwaysVisibleDefinitions(executor ToolCatalog) []model.ResponseTool {
	if executor == nil {
		return nil
	}
	definitions := executor.Definitions()
	visible := make([]model.ResponseTool, 0, len(definitions))
	for _, definition := range definitions {
		if ToolAlwaysVisible(executor, definition) {
			visible = append(visible, definition)
		}
	}
	return visible
}

// DeferredDefinitions filters out tools exposed before category discovery.
func DeferredDefinitions(executor ToolCatalog, definitions []model.ResponseTool) []model.ResponseTool {
	deferred := make([]model.ResponseTool, 0, len(definitions))
	for _, definition := range definitions {
		if !ToolAlwaysVisible(executor, definition) {
			deferred = append(deferred, definition)
		}
	}
	return deferred
}

// Valid reports whether the class is recognized by the permission system.
func (c ToolPermissionClass) Valid() bool {
	switch c {
	case ToolPermissionSessionControl, ToolPermissionWorkspaceRead, ToolPermissionWorkspaceWrite, ToolPermissionCommand, ToolPermissionNetwork:
		return true
	default:
		return false
	}
}

// CategorizedToolCatalog optionally exposes tools one category at a time.
// Executors that only implement ToolExecutor retain the original behavior.
type CategorizedToolCatalog interface {
	ToolCatalog
	Categories() []ToolCategory
	DefinitionsForCategory(string) []model.ResponseTool
}

const (
	CategorySelectorName = "select_tool_category"
)

// CategorySelectorDefinition builds the virtual tool used to reveal one
// category at a time, optionally limited to the named tools.
func CategorySelectorDefinition(categories []ToolCategory) (model.FunctionTool, error) {
	names := make([]string, 0, len(categories))
	descriptions := make([]string, 0, len(categories))
	for _, category := range categories {
		names = append(names, category.Name)
		descriptions = append(descriptions, category.Name+": "+category.Description)
	}
	parameters, err := json.Marshal(struct {
		Type                 string   `json:"type"`
		Properties           any      `json:"properties"`
		Required             []string `json:"required"`
		AdditionalProperties bool     `json:"additionalProperties"`
	}{
		Type: "object",
		Properties: map[string]any{
			"category": map[string]any{"type": "string", "enum": names},
			"tools": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Names of tools in this category to reveal. Pass an empty array to reveal every tool in the category.",
			},
		},
		Required:             []string{"category", "tools"},
		AdditionalProperties: false,
	})
	if err != nil {
		return model.FunctionTool{}, err
	}
	strict := true
	return model.FunctionTool{
		Name:        CategorySelectorName,
		Description: "Reveal tools by category using a tool's exact registered name or a declared alias. Categories: " + strings.Join(descriptions, "; "),
		Parameters:  parameters,
		Strict:      &strict,
	}, nil
}

// ParseCategorySelection validates the arguments returned for the virtual
// category selector. An empty tool list means the whole category.
func ParseCategorySelection(arguments string, categories []ToolCategory) (string, []string, error) {
	var input struct {
		Category string   `json:"category"`
		Tools    []string `json:"tools"`
	}
	decoder := json.NewDecoder(strings.NewReader(arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return "", nil, fmt.Errorf("invalid category selection: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", nil, errors.New("invalid category selection: expected one JSON object")
	}
	for _, category := range categories {
		if input.Category != category.Name {
			continue
		}
		tools := make([]string, 0, len(input.Tools))
		seen := make(map[string]struct{}, len(input.Tools))
		for _, name := range input.Tools {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			tools = append(tools, name)
		}
		return input.Category, tools, nil
	}
	return "", nil, fmt.Errorf("unknown category %q", input.Category)
}
