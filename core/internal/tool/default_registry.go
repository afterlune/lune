package tool

import (
	"fmt"

	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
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
	rootHandle, err := openWorkspaceRoot(workspace)
	if err != nil {
		return nil, err
	}
	workspacePath := rootHandle.Name()
	workspaceID := &workspaceIdentity{root: rootHandle}
	filesCategory := model.ToolCategory{Name: "files", Description: "Read, search, and modify workspace files."}
	commandCategory := model.ToolCategory{Name: "command", Description: "Run workspace commands."}
	webCategory := model.ToolCategory{Name: "web", Description: "Search the web and fetch pages."}
	workspaceRead := model.ToolMetadata{Category: filesCategory, PermissionClass: model.ToolPermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}
	workspaceWrite := model.ToolMetadata{Category: filesCategory, PermissionClass: model.ToolPermissionWorkspaceWrite, AlwaysVisible: true}
	command := model.ToolMetadata{Category: commandCategory, PermissionClass: model.ToolPermissionCommand, AlwaysVisible: true}
	network := model.ToolMetadata{Category: webCategory, PermissionClass: model.ToolPermissionNetwork, ReadOnly: true, AlwaysVisible: true}
	defaults := []ToolRegistration{
		ToolRegistration{Tool: ListDirTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
		ToolRegistration{Tool: GlobTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
		ToolRegistration{Tool: GrepTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
		ToolRegistration{Tool: ReadFileTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
		ToolRegistration{Tool: ReadImageTool{Workspace: workspacePath, workspace: workspaceID, MaxFileBytes: registryOptions.ImageMaxBytes}, Metadata: workspaceRead},
		ToolRegistration{Tool: WriteFileTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceWrite},
		ToolRegistration{Tool: EditFileTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceWrite},
		ToolRegistration{Tool: CommandTool{Workspace: workspacePath, workspace: workspaceID, Executor: registryOptions.CommandExecutor, SandboxHelperPath: registryOptions.SandboxHelperPath, CommandToolchainPaths: append([]string(nil), registryOptions.CommandToolchainPaths...), AllowLocalCommand: registryOptions.AllowLocalCommands}, Metadata: command},
		ToolRegistration{Tool: WebSearchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
		ToolRegistration{Tool: WebFetchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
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
		_ = workspaceID.closeRoot()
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
	registry.mu.Lock()
	if imgTool, ok := registry.tools["read_image"].(ReadImageTool); ok {
		imgTool.maxFileBytesRef = &registry.imageMaxBytes
		registry.tools["read_image"] = imgTool
		registry.mcpDefaults["read_image"] = mcpDefaultTool{tool: imgTool, definition: registry.definitions["read_image"]}
	}
	registry.mu.Unlock()
	registry.workspaceRoot = workspaceID
	registry.allowLocalCommands = registryOptions.AllowLocalCommands
	if err := registry.SetPermissionMode(PermissionModeWorkspace); err != nil {
		_ = registry.Close()
		return nil, err
	}
	return registry, nil
}
