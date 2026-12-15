package tool

import (
	"fmt"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

// BuiltInToolSet selects which built-in tools NewRegistryWithBuiltIns registers.
type BuiltInToolSet string

const (
	// BuiltInToolsAll registers all built-in workspace, command, and web tools.
	BuiltInToolsAll BuiltInToolSet = ""
	// BuiltInToolsWeb registers only web_search and web_fetch without a workspace root.
	BuiltInToolsWeb BuiltInToolSet = "web"
	// BuiltInToolsNone registers no built-in tools; only host/MCP tools are available.
	BuiltInToolsNone BuiltInToolSet = "none"
)

func DefaultCommandExecutor(helperPath string, allowLocal bool) publictool.CommandExecutor {
	if IsSandboxDisabled(allowLocal) {
		return DirectCommandExecutor{}
	}
	return SandboxedCommandExecutor{HelperPath: helperPath}
}

// NewDefaultRegistry creates the built-in workspace and web tools. Call Close
// when the registry is no longer in use to release its pinned workspace root.
func NewDefaultRegistry(workspace string, options ...RegistryOptions) (*Registry, error) {
	return NewRegistryWithBuiltIns(workspace, BuiltInToolsAll, options...)
}

// NewRegistryWithBuiltIns creates a tool registry with the selected built-in
// tool set and optional host tools.
func NewRegistryWithBuiltIns(workspace string, builtIns BuiltInToolSet, options ...RegistryOptions) (*Registry, error) {
	switch builtIns {
	case BuiltInToolsAll, BuiltInToolsWeb, BuiltInToolsNone:
	default:
		return nil, fmt.Errorf("unsupported built-in tool set %q", builtIns)
	}
	var registryOptions RegistryOptions
	if len(options) > 0 {
		registryOptions = options[0]
	}
	overrides := make(map[string]bool, len(registryOptions.Tools))
	for _, registration := range registryOptions.Tools {
		definition, err := prepareRegistration(registration)
		if err != nil {
			return nil, err
		}
		if overrides[definition.Name] {
			return nil, fmt.Errorf("duplicate startup tool %q", definition.Name)
		}
		overrides[definition.Name] = true
	}

	var (
		workspacePath string
		workspaceID   *workspaceIdentity
		protected     ProtectedPathSet
		defaults      []ToolRegistration
	)
	webCategory := model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."}
	network := model.ToolMetadata{Category: webCategory, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true}

	switch builtIns {
	case BuiltInToolsAll:
		rootHandle, err := openWorkspaceRoot(workspace)
		if err != nil {
			return nil, err
		}
		workspacePath = rootHandle.Name()
		workspaceID = &workspaceIdentity{root: rootHandle}
		protected = ResolveProtectedPaths(workspacePath, registryOptions.StateDir)
		filesCategory := model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}
		commandCategory := model.ToolCategory{Name: "command", Description: "Run workspace commands."}
		workspaceRead := model.ToolMetadata{Category: filesCategory, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}
		workspaceWrite := model.ToolMetadata{Category: filesCategory, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true}
		command := model.ToolMetadata{Category: commandCategory, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true}
		defaults = []ToolRegistration{
			{Tool: ListDirTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: GlobTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: GrepTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: ReadFileTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: ReadImageTool{Workspace: workspacePath, workspace: workspaceID, MaxFileBytes: registryOptions.ImageMaxBytes}, Metadata: workspaceRead},
			{Tool: WriteFileTool{Workspace: workspacePath, workspace: workspaceID, StateDir: registryOptions.StateDir, ProtectedPaths: protected.FileWrite}, Metadata: workspaceWrite},
			{Tool: EditFileTool{Workspace: workspacePath, workspace: workspaceID, StateDir: registryOptions.StateDir, ProtectedPaths: protected.FileWrite}, Metadata: workspaceWrite},
			{Tool: CommandTool{Workspace: workspacePath, workspace: workspaceID, StateDir: registryOptions.StateDir, Executor: registryOptions.CommandExecutor, SandboxHelperPath: registryOptions.SandboxHelperPath, CommandToolchainPaths: append([]string(nil), registryOptions.CommandToolchainPaths...), ProtectedPaths: protected.CommandReadOnly, AllowLocalCommand: registryOptions.AllowLocalCommands, OutputMaxLines: registryOptions.CommandOutputMaxLines}, Metadata: command},
			{Tool: WebSearchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
			{Tool: WebFetchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
		}
	case BuiltInToolsWeb:
		defaults = []ToolRegistration{
			{Tool: WebSearchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
			{Tool: WebFetchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
		}
	case BuiltInToolsNone:
	}

	registrations := make([]ToolRegistration, 0, len(defaults)+len(registryOptions.Tools))
	for _, registration := range defaults {
		if !overrides[registration.Tool.Definition().Name] {
			registrations = append(registrations, registration)
		}
	}
	registrations = append(registrations, registryOptions.Tools...)
	registry, err := newRegistry(registryOptions.Logger, registrations...)
	if err != nil {
		if workspaceID != nil {
			_ = workspaceID.closeRoot()
		}
		return nil, err
	}
	registry.mcpDefaults = make(map[string]mcpDefaultTool, len(defaults))
	for _, registration := range defaults {
		name := registration.Tool.Definition().Name
		if !overrides[name] {
			registry.mcpDefaults[name] = mcpDefaultTool{tool: registration.Tool, definition: registry.definitions[name]}
		}
	}
	registry.SetImageMaxBytes(registryOptions.ImageMaxBytes)
	registry.SetCommandOutputMaxLines(registryOptions.CommandOutputMaxLines)
	registry.mu.Lock()
	if imgTool, ok := registry.tools["read_image"].(ReadImageTool); ok {
		imgTool.maxFileBytesRef = &registry.imageMaxBytes
		registry.tools["read_image"] = imgTool
		registry.mcpDefaults["read_image"] = mcpDefaultTool{tool: imgTool, definition: registry.definitions["read_image"]}
	}
	if cmdTool, ok := registry.tools["command"].(CommandTool); ok {
		cmdTool.outputMaxLinesRef = &registry.commandOutputMaxLines
		registry.tools["command"] = cmdTool
		if original, exists := registry.mcpDefaults["command"]; exists {
			original.tool = cmdTool
			registry.mcpDefaults["command"] = original
		}
	}
	registry.mu.Unlock()
	registry.workspaceRoot = workspaceID
	registry.stateDir = registryOptions.StateDir
	registry.protectedPaths = protected
	registry.allowLocalCommands = registryOptions.AllowLocalCommands
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		_ = registry.Close()
		return nil, err
	}
	return registry, nil
}
