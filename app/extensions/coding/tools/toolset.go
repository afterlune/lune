// Package tools provides the externalized coding, command, and web toolset
// for Lune.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	codingworkspace "github.com/afterlune/lune/app/extensions/coding/workspace"
)

// BuiltInToolSet selects which coding tools Toolset registers.
type BuiltInToolSet string

const (
	// BuiltInToolsAll registers all workspace, command, and web tools.
	BuiltInToolsAll BuiltInToolSet = ""
	// BuiltInToolsWeb registers only web_search and web_fetch without a workspace root.
	BuiltInToolsWeb BuiltInToolSet = "web"
	// BuiltInToolsNone registers no built-in coding tools.
	BuiltInToolsNone BuiltInToolSet = "none"
)

// DefaultCommandExecutor returns the unisolated direct executor. Hosts requiring
// OS sandbox enforcement pass ext/sandbox/executor.SandboxedCommandExecutor.
func DefaultCommandExecutor() publictool.CommandExecutor {
	return DirectCommandExecutor{}
}

// ToolsetOptions configures a coding Toolset.
type ToolsetOptions struct {
	Workspace             string
	StateDir              string
	BuiltIns              BuiltInToolSet
	CommandExecutor       publictool.CommandExecutor
	CommandManager        interface{ Active(string, string) bool }
	SandboxHelperPath     string
	CommandToolchainPaths []string
	AllowLocalCommands    bool
	ImageMaxBytes         int64
	CommandOutputMaxLines int
}

// Toolset owns the coding/command/web tool instances, the pinned workspace root,
// and dynamic limits (image max bytes, command output max lines, toolchain paths).
type Toolset struct {
	mu            sync.RWMutex
	workspace     string
	workspaceRoot *workspaceIdentity
	stateDir      string
	protected     ProtectedPathSet
	registrations []publictool.Registration
	tools         map[string]Tool

	imageMaxBytes         atomic.Int64
	commandOutputMaxLines atomic.Int64
	toolchainPaths        []string
	commandTool           *CommandTool
	readImageTool         *ReadImageTool
}

// PrepareWorkspaceRebind opens and validates a replacement directory without
// changing the active root. Commit performs only an atomic in-memory swap.
func (t *Toolset) PrepareWorkspaceRebind(ctx context.Context) (storage.WorkspaceRebind, error) {
	if t == nil {
		return nil, errors.New("coding toolset is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.mu.RLock()
	workspace := t.workspace
	identity := t.workspaceRoot
	stateDir := t.stateDir
	t.mu.RUnlock()
	if identity == nil {
		id, err := codingworkspace.FilesystemIdentity(workspace)
		if err != nil {
			return nil, err
		}
		return &preparedToolsetWorkspace{toolset: t, workspace: workspace, identity: id, protected: ResolveProtectedPaths(workspace, stateDir)}, nil
	}
	root, err := openWorkspaceRoot(workspace)
	if err != nil {
		return nil, err
	}
	id, err := codingworkspace.FilesystemIdentity(workspace)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	current, err := os.Stat(root.Name())
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(opened, current) {
		_ = root.Close()
		return nil, errors.New("workspace changed while preparing rebind")
	}
	return &preparedToolsetWorkspace{toolset: t, workspace: root.Name(), root: root, identity: id, protected: ResolveProtectedPaths(root.Name(), stateDir)}, nil
}

type preparedToolsetWorkspace struct {
	toolset   *Toolset
	workspace string
	root      *os.Root
	identity  string
	protected ProtectedPathSet
	done      bool
}

func (p *preparedToolsetWorkspace) Identity() string { return p.identity }

func (p *preparedToolsetWorkspace) Commit() {
	if p == nil || p.done {
		return
	}
	p.done = true
	p.toolset.mu.Lock()
	p.toolset.workspace = p.workspace
	p.toolset.protected = p.protected
	identity := p.toolset.workspaceRoot
	p.toolset.mu.Unlock()
	if p.root != nil {
		if identity != nil {
			identity.swapRoot(p.root)
		} else {
			_ = p.root.Close()
		}
		p.root = nil
	}
}

func (p *preparedToolsetWorkspace) Abort() {
	if p == nil || p.done {
		return
	}
	p.done = true
	if p.root != nil {
		_ = p.root.Close()
		p.root = nil
	}
}

// Name identifies the coding toolset.
func (t *Toolset) Name() string { return "lune.coding.tools" }

// Close releases the pinned workspace root handle.
func (t *Toolset) Close(context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	root := t.workspaceRoot
	t.workspaceRoot = nil
	t.mu.Unlock()
	if root == nil {
		return nil
	}
	return root.closeRoot()
}

// Registrations returns the tool registrations to pass in core.Config.Tools.
func (t *Toolset) Registrations() []publictool.Registration {
	if t == nil {
		return nil
	}
	out := make([]publictool.Registration, len(t.registrations))
	copy(out, t.registrations)
	return out
}

// SetImageMaxBytes updates the maximum file size accepted by read_image.
func (t *Toolset) SetImageMaxBytes(limit int64) {
	if t == nil {
		return
	}
	t.imageMaxBytes.Store(limit)
}

// SetCommandOutputMaxLines updates the optional maximum line count for command output.
func (t *Toolset) SetCommandOutputMaxLines(limit int) {
	if t == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	t.commandOutputMaxLines.Store(int64(limit))
}

// CommandOutputMaxLines returns the active optional maximum line count for command output.
func (t *Toolset) CommandOutputMaxLines() int {
	if t == nil {
		return 0
	}
	return int(t.commandOutputMaxLines.Load())
}

// SetCommandToolchainPaths validates and updates read-only toolchain paths exposed to sandboxes.
func (t *Toolset) SetCommandToolchainPaths(paths []string) error {
	normalized, err := NormalizeCommandToolchainPaths(paths)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.toolchainPaths = normalized
	if t.commandTool != nil {
		t.commandTool.SetCommandToolchainPaths(normalized)
	}
	t.mu.Unlock()
	return nil
}

// CommandToolchainPaths returns the active normalized toolchain paths.
func (t *Toolset) CommandToolchainPaths() []string {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, len(t.toolchainPaths))
	copy(out, t.toolchainPaths)
	return out
}

// SetCommandManager attaches a command manager and adds command_status/command_stop
// to Registrations when command is present.
func (t *Toolset) SetCommandManager(manager CommandManagerRef) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.commandTool == nil {
		return
	}
	t.commandTool.Manager = manager
	for i, reg := range t.registrations {
		if reg.Tool != nil && reg.Tool.Definition().Name == "command" {
			t.registrations[i].Tool = *t.commandTool
			break
		}
	}
	t.tools["command"] = *t.commandTool
	if manager == nil {
		return
	}
	cmdCat := publictool.Category{Name: "command", Description: "Run workspace commands."}
	for _, stop := range []bool{false, true} {
		perm := publictool.PermissionWorkspaceRead
		if stop {
			perm = publictool.PermissionCommand
		}
		control := CommandControlTool{Manager: manager, Stop: stop}
		name := control.Definition().Name
		if _, exists := t.tools[name]; exists {
			continue
		}
		reg := publictool.Registration{
			Tool: control,
			Metadata: publictool.Metadata{
				Category:               cmdCat,
				PermissionClass:        perm,
				ReadOnly:               !stop,
				SuppressRepeatReadHint: !stop,
			},
		}
		t.registrations = append(t.registrations, reg)
		t.tools[name] = control
	}
}

// NewToolset constructs a coding Toolset according to opts.
func NewToolset(opts ToolsetOptions) (*Toolset, error) {
	switch opts.BuiltIns {
	case BuiltInToolsAll, BuiltInToolsWeb, BuiltInToolsNone:
	default:
		return nil, fmt.Errorf("unsupported built-in tool set %q", opts.BuiltIns)
	}
	normalizedToolchains, err := NormalizeCommandToolchainPaths(opts.CommandToolchainPaths)
	if err != nil {
		return nil, err
	}
	ts := &Toolset{
		stateDir:       opts.StateDir,
		tools:          make(map[string]Tool),
		toolchainPaths: normalizedToolchains,
	}
	if opts.ImageMaxBytes > 0 {
		ts.imageMaxBytes.Store(opts.ImageMaxBytes)
	}
	if opts.CommandOutputMaxLines > 0 {
		ts.commandOutputMaxLines.Store(int64(opts.CommandOutputMaxLines))
	}

	webCategory := publictool.Category{Name: "web", Description: "Search the web and fetch pages."}
	network := publictool.Metadata{Category: webCategory, PermissionClass: publictool.PermissionNetwork, ReadOnly: true, AlwaysVisible: true}

	switch opts.BuiltIns {
	case BuiltInToolsAll:
		rootHandle, err := openWorkspaceRoot(opts.Workspace)
		if err != nil {
			return nil, err
		}
		workspacePath := rootHandle.Name()
		workspaceID := &workspaceIdentity{root: &workspaceRootLease{root: rootHandle}}
		protected := ResolveProtectedPaths(workspacePath, opts.StateDir)
		ts.workspace = workspacePath
		ts.workspaceRoot = workspaceID
		ts.protected = protected

		filesCategory := publictool.Category{Name: "files", Description: "Read, search, and modify workspace files."}
		commandCategory := publictool.Category{Name: "command", Description: "Run workspace commands."}
		workspaceRead := publictool.Metadata{Category: filesCategory, PermissionClass: publictool.PermissionWorkspaceRead, ReadOnly: true, AlwaysVisible: true}
		workspaceWrite := publictool.Metadata{Category: filesCategory, PermissionClass: publictool.PermissionWorkspaceWrite, AlwaysVisible: true}
		commandMeta := publictool.Metadata{Category: commandCategory, PermissionClass: publictool.PermissionCommand, AlwaysVisible: true}

		imgTool := ReadImageTool{
			Workspace:       workspacePath,
			workspace:       workspaceID,
			MaxFileBytes:    opts.ImageMaxBytes,
			maxFileBytesRef: &ts.imageMaxBytes,
		}
		cmdTool := CommandTool{
			Workspace:             workspacePath,
			workspace:             workspaceID,
			StateDir:              opts.StateDir,
			Executor:              opts.CommandExecutor,
			SandboxHelperPath:     opts.SandboxHelperPath,
			CommandToolchainPaths: append([]string(nil), normalizedToolchains...),
			ProtectedPaths:        protected.CommandReadOnly,
			AllowLocalCommand:     opts.AllowLocalCommands,
			OutputMaxLines:        opts.CommandOutputMaxLines,
			outputMaxLinesRef:     &ts.commandOutputMaxLines,
			toolchainPathsRef:     &ts.toolchainPaths,
			toolchainMu:           &ts.mu,
		}
		ts.readImageTool = &imgTool
		ts.commandTool = &cmdTool
		ts.registrations = []publictool.Registration{
			{Tool: ListDirTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: GlobTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: GrepTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: ReadFileTool{Workspace: workspacePath, workspace: workspaceID}, Metadata: workspaceRead},
			{Tool: imgTool, Metadata: workspaceRead},
			{Tool: WriteFileTool{Workspace: workspacePath, workspace: workspaceID, StateDir: opts.StateDir, ProtectedPaths: protected.FileWrite}, Metadata: workspaceWrite},
			{Tool: EditFileTool{Workspace: workspacePath, workspace: workspaceID, StateDir: opts.StateDir, ProtectedPaths: protected.FileWrite}, Metadata: workspaceWrite},
			{Tool: cmdTool, Metadata: commandMeta},
			{Tool: WebSearchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
			{Tool: WebFetchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
		}
	case BuiltInToolsWeb:
		ts.registrations = []publictool.Registration{
			{Tool: WebSearchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
			{Tool: WebFetchTool{httpClient: defaultWebHTTPClient}, Metadata: network},
		}
	case BuiltInToolsNone:
	}

	for _, reg := range ts.registrations {
		ts.tools[reg.Tool.Definition().Name] = reg.Tool
	}
	return ts, nil
}

// Run executes a tool directly from the Toolset (used by package tests).
func (t *Toolset) Run(ctx context.Context, name string, args json.RawMessage) Result {
	t.mu.RLock()
	tool, ok := t.tools[name]
	t.mu.RUnlock()
	if !ok {
		return Result{Err: errors.New("unknown tool: " + name)}
	}
	return tool.Run(ctx, args)
}
