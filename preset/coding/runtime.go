package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/model"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	"github.com/afterlune/lune/core/tool"
	"github.com/afterlune/lune/ext/coding/commands"
	"github.com/afterlune/lune/ext/coding/instructions"
	"github.com/afterlune/lune/ext/coding/prompt"
	"github.com/afterlune/lune/ext/coding/tools"
	"github.com/afterlune/lune/ext/mcp"
	"github.com/afterlune/lune/ext/team"
	"github.com/afterlune/lune/ext/workflow/askuser"
	"github.com/afterlune/lune/ext/workflow/goals"
	"github.com/afterlune/lune/ext/workflow/plan"
)

// Config configures a coding Runtime.
type Config struct {
	core.Config
	// BuiltInTools selects which built-in coding/web tools Toolset registers.
	BuiltInTools tools.BuiltInToolSet
	// Commands configures background and foreground command execution limits.
	Commands tool.CommandOptions
	// CommandToolchainPaths grants command sandboxes read-only access to host toolchains.
	CommandToolchainPaths []string
	// MCPServers overrides ProjectConfig.MCPServers when non-nil.
	MCPServers map[string]mcp.ServerConfig
	// Memory controls the default engram MCP server.
	Memory mcp.MemoryConfig
	// RestoreEnabledMCP restores and persists enabled MCP servers across restarts.
	RestoreEnabledMCP bool
	// BrowserOpener customizes how authorization URLs are presented.
	BrowserOpener mcp.BrowserOpener
	// CredentialStorage customizes where OAuth credentials are stored.
	CredentialStorage mcp.CredentialStorage
	// TeamOptions optionally enables the external delegate_team tool runner.
	TeamOptions *team.Options
}

// Runtime embeds *core.Core and owns the externalized coding tools, command
// manager, and MCP manager lifecycles.
type Runtime struct {
	*core.Core
	MCP      *mcp.Manager
	Commands *commands.Manager
	Toolset  *tools.Toolset
	AskUser  *askuser.Manager
	Goals    *goals.Manager
	Team     *team.Runner

	mcpExt         *mcp.Extension
	memoryDisabled bool
	mu             sync.Mutex
	mcpServers     map[string]mcp.ServerConfig
}

type commandLifecycleExt struct {
	manager *commands.Manager
}

func (e commandLifecycleExt) Name() string           { return "lune.coding.commands" }
func (e commandLifecycleExt) Install(ext.Host) error { return nil }
func (e commandLifecycleExt) Close(ctx context.Context) error {
	if e.manager == nil {
		return nil
	}
	return e.manager.Close(ctx)
}

type commandScopeObserver struct {
	manager *commands.Manager
}

func (o commandScopeObserver) OnTurnEvent(_ context.Context, event ext.TurnLifecycleEvent) {
	if o.manager == nil || event.ExecutionID == "" {
		return
	}
	switch event.Kind {
	case ext.TurnStarted:
		_ = o.manager.OpenScope(event.ExecutionID, context.Background())
	case ext.TurnFinished, ext.TurnPaused:
		_ = o.manager.StopScope(context.Background(), event.ExecutionID, "")
	}
}

// New constructs a Core runtime wired with coding tools, command management,
// and the MCP extension.
//
// Any storage extension supplied in cfg.Extensions stays ahead of the command,
// toolset, and MCP extensions so Core's LIFO close shuts down MCP, commands,
// and toolset before storage and locks.
func New(cfg Config) (*Runtime, error) {
	var rawServers map[string]mcp.ServerConfig
	if cfg.MCPServers != nil {
		rawServers = mcp.CloneServers(cfg.MCPServers)
	} else if cfg.ProjectConfig != nil {
		rawServers = convertMCPServers(cfg.ProjectConfig.MCPServers)
	}
	resolvedServers := mcp.ResolveServers(rawServers, cfg.Memory.Disabled)

	coreCfg := cfg.Config
	workspace := coreCfg.Workspace
	if cfg.BuiltInTools == tools.BuiltInToolsAll && workspace == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("get workspace: %w", err)
		}
		workspace = wd
		coreCfg.Workspace = wd
	}

	executor := coreCfg.CommandExecutor
	if executor == nil {
		executor = tools.DefaultCommandExecutor()
		coreCfg.CommandExecutor = executor
	}

	var imageMaxBytes int64
	var commandOutputMaxLines int
	if cfg.ProjectConfig != nil {
		imageMaxBytes = cfg.ProjectConfig.Attachments.ImageMaxBytes()
		commandOutputMaxLines = cfg.ProjectConfig.Runtime.CommandOutputMaxLines
	}

	toolset, err := tools.NewToolset(tools.ToolsetOptions{
		Workspace:             workspace,
		StateDir:              coreCfg.StateDir,
		BuiltIns:              cfg.BuiltInTools,
		CommandExecutor:       executor,
		SandboxHelperPath:     coreCfg.SandboxHelperPath,
		CommandToolchainPaths: cfg.CommandToolchainPaths,
		AllowLocalCommands:    coreCfg.AllowLocalCommand,
		ImageMaxBytes:         imageMaxBytes,
		CommandOutputMaxLines: commandOutputMaxLines,
	})
	if err != nil {
		return nil, err
	}

	var cmdMgr *commands.Manager
	if cfg.BuiltInTools == tools.BuiltInToolsAll {
		var cmdStore commands.Store
		if coreCfg.SessionStore != nil {
			cmdStore = commands.NewDocumentStore(coreCfg.SessionStore, "")
		} else {
			cmdStore = commands.NewDocumentStore(storageMemory.NewSessionStore(), "")
		}
		cmdMgr, err = commands.New(context.Background(), cmdStore, executor, cfg.Commands, nil)
		if err != nil {
			_ = toolset.Close(context.Background())
			return nil, err
		}
		toolset.SetCommandManager(cmdMgr)
		coreCfg.BeforeFinalizeHooks = append(slices.Clone(coreCfg.BeforeFinalizeHooks), commands.NewFinalizeHook(cmdMgr))
		coreCfg.TurnObservers = append(slices.Clone(coreCfg.TurnObservers), commandScopeObserver{manager: cmdMgr})
	}

	// Merge coding tools ahead of caller-supplied overrides (deduplicating by name).
	overrideNames := make(map[string]bool, len(coreCfg.Tools))
	for _, reg := range coreCfg.Tools {
		if reg.Tool != nil {
			overrideNames[reg.Tool.Definition().Name] = true
		}
	}
	mergedTools := make([]tool.Registration, 0, len(toolset.Registrations())+len(coreCfg.Tools)+1)
	for _, reg := range toolset.Registrations() {
		if reg.Tool != nil && !overrideNames[reg.Tool.Definition().Name] {
			mergedTools = append(mergedTools, reg)
		}
	}
	goalMgr := goals.NewManager(nil)
	if !overrideNames[askuser.ToolName] {
		mergedTools = append(mergedTools, askuser.Registration())
	}
	for _, reg := range goalMgr.Store().Tools(goalMgr.ActiveRef) {
		if reg.Tool != nil && !overrideNames[reg.Tool.Definition().Name] {
			mergedTools = append(mergedTools, reg)
		}
	}
	var teamRunner *team.Runner
	if cfg.TeamOptions != nil {
		var teamErr error
		teamRunner, teamErr = team.NewRunner(*cfg.TeamOptions)
		if teamErr != nil {
			if cmdMgr != nil {
				_ = cmdMgr.Close(context.Background())
			}
			_ = toolset.Close(context.Background())
			return nil, teamErr
		}
		if !overrideNames[team.ToolName] {
			mergedTools = append(mergedTools, teamRunner.Registration())
		}
	}
	mergedTools = append(mergedTools, coreCfg.Tools...)
	coreCfg.Tools = mergedTools

	mcpExt := mcp.NewExtension(nil)
	coreCfg.ContextContributors = append(slices.Clone(coreCfg.ContextContributors), prompt.Contributor{}, plan.Contributor{}, goals.Contributor{Store: goalMgr.Store()})
	coreCfg.TurnObservers = append(slices.Clone(coreCfg.TurnObservers), goalMgr)
	if coreCfg.InstructionProvider == nil && cfg.BuiltInTools == tools.BuiltInToolsAll {
		coreCfg.InstructionProvider = instructions.NewProvider(toolset)
	}
	exts := slices.Clone(cfg.Extensions)
	exts = append(exts, toolset)
	if cmdMgr != nil {
		exts = append(exts, commandLifecycleExt{manager: cmdMgr})
	}
	exts = append(exts, mcpExt)
	coreCfg.Extensions = exts

	c, err := core.New(coreCfg)
	if err != nil {
		if cmdMgr != nil {
			_ = cmdMgr.Close(context.Background())
		}
		_ = toolset.Close(context.Background())
		return nil, err
	}
	if err := c.SetPermissionMode(core.PermissionWorkspace); err != nil {
		_ = c.Close(context.Background())
		return nil, err
	}
	goalMgr.SetHost(c)

	mcpWorkspace := c.Workspace()
	if mcpWorkspace == "" {
		mcpWorkspace = coreCfg.StateDir
		if mcpWorkspace == "" {
			mcpWorkspace = os.TempDir()
		}
	}
	mcpStateDir := coreCfg.StateDir
	if mcpStateDir == "" {
		mcpStateDir = os.TempDir()
	}

	limits := mcpLimitsFromAttachments(c.ProjectAttachmentLimits())
	mgr, err := mcp.NewManager(mcp.Options{
		Workspace:      mcpWorkspace,
		StateDir:       mcpStateDir,
		Servers:        resolvedServers,
		Limits:         limits,
		RestoreEnabled: cfg.RestoreEnabledMCP,
		Logger:         coreCfg.Logger,
		Browser:        cfg.BrowserOpener,
		Credentials:    cfg.CredentialStorage,
		ReplaceTools:   c.ReplaceToolGroup,
		ReplaceToolOverrides: func(_, source string, registrations []tool.Registration) error {
			return c.ReplaceToolGroupWithOverrides(source, registrations)
		},
		OnOverrideChange:   mcpExt.EmitOverrideChange,
		RequestInteraction: c.RequestToolInteraction,
	})
	if err != nil {
		_ = c.Close(context.Background())
		return nil, err
	}
	mcpExt.SetManager(mgr)
	if cfg.RestoreEnabledMCP {
		for _, restoreErr := range mgr.RestoreEnabled() {
			if coreCfg.Logger != nil {
				coreCfg.Logger.Warn("could not restore enabled MCP server", "error_type", fmt.Sprintf("%T", restoreErr))
			}
		}
	}

	return &Runtime{
		Core:           c,
		MCP:            mgr,
		Commands:       cmdMgr,
		Toolset:        toolset,
		AskUser:        askuser.NewManager(c.DocumentStore()),
		Goals:          goalMgr,
		Team:           teamRunner,
		mcpExt:         mcpExt,
		memoryDisabled: cfg.Memory.Disabled,
		mcpServers:     mcp.CloneServers(resolvedServers),
	}, nil
}

// PendingUserQuestion returns the active ask_user wait for sessionID, if any.
func (r *Runtime) PendingUserQuestion(ctx context.Context, sessionID string) (*askuser.Request, error) {
	if r == nil || r.Core == nil || r.AskUser == nil {
		return nil, nil
	}
	return r.AskUser.Pending(ctx, r.Core, sessionID)
}

// ResolveUserQuestion validates and resolves a pending ask_user wait.
func (r *Runtime) ResolveUserQuestion(ctx context.Context, sessionID string, answer askuser.Answer) error {
	return r.ResolveUserQuestionWithPermissionLimit(ctx, sessionID, answer, "")
}

// ResolveUserQuestionWithPermissionLimit validates and resolves a pending ask_user
// wait, capping resumption permissions to limit when non-empty.
func (r *Runtime) ResolveUserQuestionWithPermissionLimit(ctx context.Context, sessionID string, answer askuser.Answer, limit core.PermissionMode) error {
	if r == nil || r.Core == nil || r.AskUser == nil {
		return errors.New("askuser manager is unavailable")
	}
	return r.AskUser.Resolve(ctx, r.Core, sessionID, answer, limit)
}

// SaveUserQuestionDraft persists an unsubmitted ask_user draft after validating wait identity.
func (r *Runtime) SaveUserQuestionDraft(ctx context.Context, sessionID string, wait askuser.Answer, draft askuser.Draft) error {
	if r == nil || r.Core == nil || r.AskUser == nil {
		return errors.New("askuser manager is unavailable")
	}
	return r.AskUser.SaveDraftChecked(ctx, r.Core, sessionID, wait, draft)
}

// SaveUserQuestionDraftPayload persists an opaque JSON ask_user draft payload after validating wait identity.
func (r *Runtime) SaveUserQuestionDraftPayload(ctx context.Context, sessionID string, wait askuser.Answer, payload []byte) error {
	if r == nil || r.Core == nil || r.AskUser == nil {
		return errors.New("askuser manager is unavailable")
	}
	return r.AskUser.SaveDraftPayloadChecked(ctx, r.Core, sessionID, wait, payload)
}

// CompleteSubagentDispatch delivers results for a suspended async delegate_team wait.
func (r *Runtime) CompleteSubagentDispatch(ctx context.Context, sessionID, dispatchID string, results []team.MemberResult) error {
	if r == nil || r.Core == nil {
		return errors.New("runtime is unavailable")
	}
	return team.CompleteAsyncDispatch(ctx, r.Core, sessionID, dispatchID, results)
}

// ImplementPlan validates sourceExecutionID's proposed plan and submits an execution turn.
func (r *Runtime) ImplementPlan(ctx context.Context, sessionID, sourceExecutionID string, options plan.ImplementationOptions) (plan.Implementation, error) {
	if r == nil || r.Core == nil {
		return plan.Implementation{}, errors.New("runtime is unavailable")
	}
	return plan.ImplementPlan(ctx, r.Core, sessionID, sourceExecutionID, options)
}

func (r *Runtime) GetGoal(ctx context.Context, sessionID string) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.Get(ctx, sessionID)
}

func (r *Runtime) CreateGoal(ctx context.Context, sessionID string, options goals.CreateOptions) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.Create(ctx, sessionID, options)
}

func (r *Runtime) EditGoal(ctx context.Context, sessionID, objective string) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.Edit(ctx, sessionID, objective)
}

func (r *Runtime) PauseGoal(ctx context.Context, sessionID string) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.Pause(ctx, sessionID)
}

func (r *Runtime) ResumeGoal(ctx context.Context, sessionID string, opts ...goals.ResumeOptions) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.Resume(ctx, sessionID, opts...)
}

func (r *Runtime) SetGoalBudget(ctx context.Context, sessionID string, budget *int64) (*goals.Goal, error) {
	if r == nil || r.Goals == nil {
		return nil, errors.New("goals manager is unavailable")
	}
	return r.Goals.SetBudget(ctx, sessionID, budget)
}

func (r *Runtime) ClearGoal(ctx context.Context, sessionID string) error {
	if r == nil || r.Goals == nil {
		return errors.New("goals manager is unavailable")
	}
	return r.Goals.Clear(ctx, sessionID)
}

// ListCommands lists background and foreground commands for sessionID.
func (r *Runtime) ListCommands(ctx context.Context, sessionID string) ([]tool.CommandInfo, error) {
	if r == nil || r.Commands == nil {
		return nil, nil
	}
	return r.Commands.List(ctx, sessionID, "")
}

// ReadCommand reads bounded output from a command owned by sessionID.
func (r *Runtime) ReadCommand(ctx context.Context, sessionID, id string, opts tool.CommandReadOptions) (tool.CommandOutput, error) {
	if r == nil || r.Commands == nil {
		return tool.CommandOutput{}, errors.New("command manager is unavailable")
	}
	return r.Commands.Read(ctx, sessionID, id, "", "", opts)
}

// StopCommand stops a command owned by sessionID.
func (r *Runtime) StopCommand(ctx context.Context, sessionID, id string) (tool.CommandOutput, error) {
	if r == nil || r.Commands == nil {
		return tool.CommandOutput{}, errors.New("command manager is unavailable")
	}
	return r.Commands.Stop(ctx, sessionID, id, "", "")
}

// CommandToolchainPaths returns the active normalized command toolchain paths.
func (r *Runtime) CommandToolchainPaths() []string {
	if r == nil || r.Toolset == nil {
		return nil
	}
	return r.Toolset.CommandToolchainPaths()
}

// SetCommandToolchainPaths validates and updates command sandbox toolchain paths.
func (r *Runtime) SetCommandToolchainPaths(paths []string) error {
	if r == nil || r.Toolset == nil {
		return errors.New("coding toolset is unavailable")
	}
	return r.Toolset.SetCommandToolchainPaths(paths)
}

// CommandOutputMaxLines returns the active optional maximum line count for command output.
func (r *Runtime) CommandOutputMaxLines() int {
	if r == nil || r.Toolset == nil {
		return 0
	}
	return r.Toolset.CommandOutputMaxLines()
}

// MCPServers returns the status of every configured MCP server.
func (r *Runtime) MCPServers() []mcp.ServerStatus {
	if r == nil || r.MCP == nil {
		return nil
	}
	return r.MCP.List()
}

// EnableMCPServer connects and enables a configured MCP server when no task is running.
func (r *Runtime) EnableMCPServer(name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("change MCP servers", func() error {
		return r.MCP.Enable(name)
	})
}

// DisableMCPServer disconnects and disables an MCP server when no task is running.
func (r *Runtime) DisableMCPServer(name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("change MCP servers", func() error {
		return r.MCP.Disable(name)
	})
}

// AuthenticateMCPServer runs interactive OAuth authorization for an MCP server when idle.
func (r *Runtime) AuthenticateMCPServer(ctx context.Context, name string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.Core.WithIdleRuntimeConfigLock("authorize an MCP server", func() error {
		return r.MCP.Authorize(ctx, name)
	})
}

// OpenMCPURL opens an MCP elicitation URL through the configured browser opener.
func (r *Runtime) OpenMCPURL(serverName, target string) error {
	if r == nil || r.MCP == nil {
		return errors.New("MCP manager is unavailable")
	}
	return r.MCP.OpenElicitationURL(serverName, target)
}

// ReloadProjectConfig reloads Core configuration and applies coding-tool and MCP updates.
func (r *Runtime) ReloadProjectConfig(ctx context.Context, project core.ProjectConfig, personalInstructions string) (core.ConfigReloadResult, error) {
	if r == nil || r.Core == nil {
		return core.ConfigReloadResult{}, errors.New("runtime is unavailable")
	}
	res, err := r.Core.ReloadProjectConfig(ctx, project, personalInstructions)
	if err != nil {
		return res, err
	}
	if r.Toolset != nil {
		r.Toolset.SetImageMaxBytes(project.Attachments.ImageMaxBytes())
		r.Toolset.SetCommandOutputMaxLines(project.Runtime.CommandOutputMaxLines)
	}
	if r.MCP == nil {
		return res, nil
	}
	nextMCP := mcp.ResolveServers(convertMCPServers(project.MCPServers), r.memoryDisabled)
	limits := mcpLimitsFromAttachments(r.Core.ProjectAttachmentLimits())

	r.mu.Lock()
	mcpChanged := !mcpServerMapsEqual(r.mcpServers, nextMCP)
	r.mu.Unlock()

	appliedMCP := false
	if mcpChanged {
		lockErr := r.Core.WithIdleRuntimeConfigLock("update MCP servers", func() error {
			for _, mcpErr := range r.MCP.UpdateServers(nextMCP, limits) {
				if mcpErr != nil {
					res.MCPWarnings = append(res.MCPWarnings, mcpErr.Error())
				}
			}
			r.mu.Lock()
			r.mcpServers = mcp.CloneServers(nextMCP)
			r.mu.Unlock()
			appliedMCP = true
			return nil
		})
		res.MCPPending = lockErr != nil || !appliedMCP
	}
	if !appliedMCP {
		r.MCP.SetLimits(limits)
	}
	return res, nil
}

// ListMCPPrompts lists prompts from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPPrompts(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.Prompt, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListPrompts(hostCtx, serverName)
}

// GetMCPPrompt retrieves a prompt from an enabled MCP server scoped to sr.
func (r *Runtime) GetMCPPrompt(ctx context.Context, sr *core.SessionRuntime, serverName, promptName string, arguments map[string]string) (mcp.PromptResult, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return mcp.PromptResult{}, err
	}
	return r.MCP.GetPrompt(hostCtx, serverName, promptName, arguments)
}

// ListMCPResources lists resource metadata from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPResources(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.Resource, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListResources(hostCtx, serverName)
}

// ListMCPResourceTemplates lists resource templates from an enabled MCP server scoped to sr.
func (r *Runtime) ListMCPResourceTemplates(ctx context.Context, sr *core.SessionRuntime, serverName string) ([]mcp.ResourceTemplate, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ListResourceTemplates(hostCtx, serverName)
}

// ReadMCPResource reads a resource from an enabled MCP server scoped to sr.
func (r *Runtime) ReadMCPResource(ctx context.Context, sr *core.SessionRuntime, serverName, uri string) (*model.ResponseInput, error) {
	hostCtx, err := r.mcpHostContext(ctx, sr)
	if err != nil {
		return nil, err
	}
	return r.MCP.ReadResource(hostCtx, serverName, uri)
}

func (r *Runtime) mcpHostContext(ctx context.Context, sr *core.SessionRuntime) (context.Context, error) {
	if r == nil || r.MCP == nil {
		return nil, errors.New("MCP manager is unavailable")
	}
	if sr == nil {
		return nil, errors.New("session runtime is required")
	}
	return sr.HostToolContext(ctx)
}

func convertMCPServers(servers map[string]core.MCPServerConfig) map[string]mcp.ServerConfig {
	if len(servers) == 0 {
		return nil
	}
	out := make(map[string]mcp.ServerConfig, len(servers))
	for name, s := range servers {
		out[name] = mcp.ServerConfig{
			Transport:         mcp.Transport(s.Transport),
			Command:           s.Command,
			Args:              slices.Clone(s.Args),
			Env:               maps.Clone(s.Env),
			InheritEnv:        slices.Clone(s.InheritEnv),
			URL:               s.URL,
			ClientMetadataURL: s.ClientMetadataURL,
			ToolOverrides:     maps.Clone(s.ToolOverrides),
		}
	}
	return out
}

func mcpLimitsFromAttachments(attachments core.AttachmentLimits) mcp.Limits {
	return mcp.Limits{
		MaxBinaryBlocks: attachments.MaxFiles,
		MaxFileBytes:    attachments.MaxFileBytes,
		MaxTotalBytes:   attachments.MaxTotalBytes,
	}
}

func mcpServerMapsEqual(a, b map[string]mcp.ServerConfig) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

var _ = json.RawMessage{}
