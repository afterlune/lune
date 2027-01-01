package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"sync"

	"github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/extensions/instructions"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/prompt"
	"github.com/afterlune/lune/app/extensions/subagent"
	"github.com/afterlune/lune/app/extensions/workflow/analysis"
	"github.com/afterlune/lune/app/extensions/workflow/askuser"
	"github.com/afterlune/lune/app/extensions/workflow/goals"
	"github.com/afterlune/lune/app/extensions/workflow/plan"
	workspacefs "github.com/afterlune/lune/app/extensions/workspace"
	"github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	storageMemory "github.com/afterlune/lune/app/internal/host/storage/memory"
	"github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/tools"
)

// Config configures the application runtime.
type Config struct {
	core.Config
	// SandboxHelperPath optionally selects the command sandbox companion binary.
	SandboxHelperPath string
	// EngramPath pins the bundled memory helper when a project selects the default command.
	EngramPath string
	// AllowLocalCommand explicitly permits unisolated local command execution.
	AllowLocalCommand bool
	// BuiltInTools selects which built-in workspace and web tools Toolset registers.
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
	// SubagentOptions enables delegation and supplies defaults for extensions.subagent.
	SubagentOptions *subagent.Config
}

// ReloadResult reports what the application reloaded immediately and whether
// MCP or subagent updates are deferred until active tasks finish.
type ReloadResult struct {
	Reloaded        bool     `json:"reloaded"`
	MCPPending      bool     `json:"mcpPending,omitempty"`
	ToolsPending    bool     `json:"toolsPending,omitempty"`
	SubagentPending bool     `json:"subagentPending,omitempty"`
	MCPWarnings     []string `json:"mcpWarnings,omitempty"`
}

type preparedWorkspaceRebind struct {
	identity string
	steps    []core.WorkspaceRebind
	done     bool
}

func (p *preparedWorkspaceRebind) Identity() string { return p.identity }

func (p *preparedWorkspaceRebind) Commit() {
	if p == nil || p.done {
		return
	}
	p.done = true
	for _, step := range p.steps {
		step.Commit()
	}
}

func (p *preparedWorkspaceRebind) Abort() {
	if p == nil || p.done {
		return
	}
	p.done = true
	for _, step := range p.steps {
		step.Abort()
	}
}

// Runtime embeds *core.Core and owns the externalized built-in tools, command
// manager, and MCP manager lifecycles.
type Runtime struct {
	*core.Core
	MCP                *mcp.Manager
	MCPInteractions    *mcp.InteractionBroker
	Commands           *commands.Manager
	Toolset            *tools.Toolset
	AskUser            *askuser.Manager
	Goals              *goals.Manager
	subagentConfig     subagent.Config
	subagentOverridden bool

	reloadMu             sync.Mutex
	memoryDisabled       bool
	engramPath           string
	explicitServers      map[string]mcp.ServerConfig
	subagentExplicitOpts *subagent.Config
	mu                   sync.Mutex
	mcpServers           map[string]mcp.ServerConfig
}

// WorkflowSettings composes the application workflows with host-owned keys.
func WorkflowSettings(extra ...core.SettingsExtension) (core.SessionSettingsResolver, error) {
	entries := []core.SettingsExtension{plan.Settings(), goals.Settings(), subagent.Settings()}
	return core.ComposeSettings(append(entries, extra...)...)
}

// MCPToolOverridePolicy returns the built-in toolset's allowed MCP override targets
// and atomic override groups.
func MCPToolOverridePolicy() *mcp.OverridePolicy {
	return &mcp.OverridePolicy{
		AllowedTargets: map[string]mcp.Transport{
			"web_search":     "",
			"web_fetch":      "",
			"command":        mcp.TransportStdio,
			"command_status": mcp.TransportStdio,
			"command_stop":   mcp.TransportStdio,
			"read_file":      mcp.TransportStdio,
			"write_file":     mcp.TransportStdio,
			"edit_file":      mcp.TransportStdio,
		},
		AtomicGroups: [][]string{
			{"command", "command_status", "command_stop"},
		},
	}
}

// ExtensionConfigValidators returns validators for all extension sections owned
// by the application.
func ExtensionConfigValidators() map[string]func(json.RawMessage) error {
	return map[string]func(json.RawMessage) error{
		mcp.ConfigKey: func(raw json.RawMessage) error {
			_, err := mcp.DecodeServers(raw, MCPToolOverridePolicy())
			return err
		},
		tools.ConfigKey: func(raw json.RawMessage) error {
			_, err := tools.DecodeConfig(raw)
			return err
		},
		plan.ConfigKey: func(raw json.RawMessage) error {
			_, err := plan.DecodeConfig(raw)
			return err
		},
		subagent.ConfigKey: func(raw json.RawMessage) error {
			_, err := subagent.DecodeConfig(raw)
			return err
		},
	}
}

// ValidateProjectExtensions validates all application extension sections on project.
func ValidateProjectExtensions(project core.ProjectConfig) error {
	return project.ValidateExtensions(ExtensionConfigValidators())
}

// MCPServersFromProject decodes MCP server configuration from project.Extensions["mcp"].
func MCPServersFromProject(project core.ProjectConfig) (map[string]mcp.ServerConfig, error) {
	if project.Extensions == nil {
		return nil, nil
	}
	return mcp.DecodeServers(project.Extensions[mcp.ConfigKey], MCPToolOverridePolicy())
}

// ToolConfigFromProject decodes built-in toolset configuration from project.Extensions["tools"].
func ToolConfigFromProject(project core.ProjectConfig) (tools.Config, error) {
	if project.Extensions == nil {
		return tools.Config{}, nil
	}
	return tools.DecodeConfig(project.Extensions[tools.ConfigKey])
}

// SubagentConfig returns the applied limits, or zero when the built-in tool is disabled.
func (r *Runtime) SubagentConfig() subagent.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.subagentConfig
}

type resolvedExtensions struct {
	tools    tools.Config
	subagent subagent.Config
	servers  map[string]mcp.ServerConfig
}

func resolveExtensions(project core.ProjectConfig, defaults *subagent.Config, overridden bool, servers map[string]mcp.ServerConfig, disableMemory bool, engramPath string) (resolvedExtensions, error) {
	var result resolvedExtensions
	var err error
	result.tools, err = ToolConfigFromProject(project)
	if err != nil {
		return result, err
	}
	result.subagent, err = subagent.ResolveConfig(project.Extensions[subagent.ConfigKey], defaults, overridden)
	if err != nil {
		return result, err
	}
	if servers == nil {
		servers, err = MCPServersFromProject(project)
	} else {
		err = mcp.ValidateServersWithPolicy(servers, MCPToolOverridePolicy())
		servers = mcp.CloneServers(servers)
	}
	if err != nil {
		return result, err
	}
	result.servers = mcp.ResolveServers(servers, disableMemory)
	if server, ok := result.servers["engram"]; ok && server.Command == "engram" && engramPath != "" {
		server.Command = engramPath
		result.servers["engram"] = server
	}
	return result, nil
}

func commandScope(tools *tools.Toolset, manager *commands.Manager) ext.AttemptHook {
	return func(ctx context.Context, id string) (func(context.Context) error, error) {
		if err := manager.OpenScope(id, ctx); err != nil {
			return nil, err
		}
		return func(cleanup context.Context) error {
			tools.ForgetEnvironment(id)
			return manager.EndAttempt(cleanup, id)
		}, nil
	}
}

// New constructs a Core runtime wired with built-in tools, command management,
// and the MCP manager.
//
// Any shutdown hook supplied in cfg.ShutdownHooks stays ahead of the command,
// toolset, and MCP hooks so Core's LIFO close shuts down MCP, commands, and
// toolset before storage and locks.
func New(cfg Config) (_ *Runtime, err error) {
	coreCfg := cfg.Config
	// Validate dependencies before wrapping the permission policy or
	// passing a command executor to managed services.
	if coreCfg.PermissionPolicy != nil && ext.IsNil(coreCfg.PermissionPolicy) || coreCfg.CommandExecutor != nil && ext.IsNil(coreCfg.CommandExecutor) || coreCfg.SessionStore != nil && ext.IsNil(coreCfg.SessionStore) {
		return nil, errors.New("invalid nil policy, command executor or session store")
	}
	validators := ExtensionConfigValidators()
	for name, fn := range coreCfg.ExtensionConfigValidators {
		if _, exists := validators[name]; exists {
			return nil, fmt.Errorf("duplicate project settings owner for %q", name)
		}
		validators[name] = fn
	}
	coreCfg.ExtensionConfigValidators = validators
	overrideNames := make(map[string]bool, len(coreCfg.Tools))
	for _, reg := range coreCfg.Tools {
		if ext.IsNil(reg.Tool) {
			return nil, errors.New("configured tool is nil")
		}
		name := reg.Tool.Definition().Name
		if overrideNames[name] {
			return nil, fmt.Errorf("duplicate configured tool %q", name)
		}
		overrideNames[name] = true
	}
	explicitSubagentOpts := cfg.SubagentOptions
	if explicitSubagentOpts != nil {
		copied := *explicitSubagentOpts
		explicitSubagentOpts = &copied
	}
	overridden := overrideNames[subagent.ToolName]
	project := core.DefaultProjectConfig()
	if cfg.ProjectConfig != nil {
		project = *cfg.ProjectConfig
	}
	explicitServers := mcp.CloneServers(cfg.MCPServers)
	if cfg.MCPServers != nil && explicitServers == nil {
		explicitServers = map[string]mcp.ServerConfig{}
	}
	settings, err := resolveExtensions(project, explicitSubagentOpts, overridden, explicitServers, cfg.Memory.Disabled, cfg.EngramPath)
	if err != nil {
		return nil, err
	}
	if coreCfg.SessionSettingsResolver == nil {
		resolver, err := WorkflowSettings()
		if err != nil {
			return nil, err
		}
		coreCfg.SessionSettingsResolver = resolver
	}
	workspace := coreCfg.Workspace
	if cfg.BuiltInTools == tools.BuiltInToolsAll {
		if workspace == "" {
			wd, err := os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("get workspace: %w", err)
			}
			workspace = wd
		}
		canonical, err := workspacefs.CanonicalPath(workspace)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace: %w", err)
		}
		workspace = canonical
		coreCfg.Workspace = canonical
		if coreCfg.WorkspaceIdentity == "" && coreCfg.WorkspaceIdentityResolver == nil {
			identityWorkspace := canonical
			if _, err := workspacefs.FilesystemIdentity(identityWorkspace); err != nil {
				return nil, fmt.Errorf("identify workspace: %w", err)
			}
			coreCfg.WorkspaceIdentityResolver = func() (string, error) {
				return workspacefs.FilesystemIdentity(identityWorkspace)
			}
		}
	}

	executor := coreCfg.CommandExecutor
	if executor == nil {
		executor = tools.DefaultCommandExecutor()
		coreCfg.CommandExecutor = executor
	}

	toolset, err := tools.NewToolset(tools.ToolsetOptions{
		Workspace:             workspace,
		StateDir:              coreCfg.StateDir,
		BuiltIns:              cfg.BuiltInTools,
		CommandExecutor:       executor,
		SandboxHelperPath:     cfg.SandboxHelperPath,
		CommandToolchainPaths: cfg.CommandToolchainPaths,
		AllowLocalCommands:    cfg.AllowLocalCommand,
		MediaMaxBytes:         project.Attachments.MediaMaxBytes(),
		CommandOutputMaxLines: settings.tools.CommandOutputMaxLines,
	})
	if err != nil {
		return nil, err
	}
	// Until Core takes ownership, only close resources created here. The
	// caller still owns any injected resources on a construction failure.
	managed := []ext.ShutdownHook{{Name: toolset.Name(), Close: toolset.Close}}
	var c *core.Core
	defer func() {
		if err == nil {
			return
		}
		if c != nil {
			err = errors.Join(err, c.Close(context.Background()))
			return
		}
		err = errors.Join(err, ext.CloseHooks(context.Background(), managed))
	}()
	coreCfg.PermissionPolicy = toolset.PermissionPolicy(coreCfg.PermissionPolicy)

	var cmdMgr *commands.Manager
	if cfg.BuiltInTools == tools.BuiltInToolsAll {
		var cmdStore commands.Store
		if coreCfg.SessionStore != nil {
			cmdStore = commands.NewDocumentStore(coreCfg.SessionStore)
		} else {
			cmdStore = commands.NewDocumentStore(storageMemory.NewSessionStore())
		}
		if caps, ok := executor.(interface{ Capabilities() []ext.Capability }); ok && coreCfg.SessionStore != nil && coreCfg.StateDir != "" && slices.Contains(caps.Capabilities(), "worker") {
			cfg.Commands.WorkerRoot = filepath.Join(coreCfg.StateDir, "command-workers")
		}
		cmdMgr, err = commands.New(context.Background(), cmdStore, executor, cfg.Commands, nil)
		if err != nil {
			return nil, err
		}
		managed = append(managed, ext.ShutdownHook{Name: "lune.commands", Close: cmdMgr.Close})
		toolset.SetCommandManager(cmdMgr)
		coreCfg.SessionResources = append(slices.Clone(coreCfg.SessionResources), cmdMgr)
		coreCfg.BeforeFinalizeHooks = append(slices.Clone(coreCfg.BeforeFinalizeHooks), commands.NewFinalizeHook(cmdMgr))
		coreCfg.AttemptHooks = append(slices.Clone(coreCfg.AttemptHooks), commandScope(toolset, cmdMgr))
	}

	// Merge built-in tools ahead of caller-supplied overrides (deduplicating by name).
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
	if reg := goalMgr.Store().Registration(); !overrideNames[reg.Tool.Definition().Name] {
		mergedTools = append(mergedTools, reg)
	}
	mergedTools = append(mergedTools, coreCfg.Tools...)
	coreCfg.Tools = mergedTools

	var mgr *mcp.Manager
	interactions := mcp.NewInteractionBroker(nil)
	coreCfg.ContextContributors = append(slices.Clone(coreCfg.ContextContributors), prompt.Contributor{
		Tools:            toolset,
		Permissions:      coreCfg.PermissionProvider,
		AdvisoryReadOnly: toolset.SupportsAdvisoryReadOnly(),
	}, plan.Contributor{})
	goalMgr.Install(&coreCfg, plan.IsActive)
	coreCfg.TurnScopes = append(coreCfg.TurnScopes, analysis.Scope(coreCfg.Workspace, cmdMgr))
	if coreCfg.InstructionProvider == nil && cfg.BuiltInTools == tools.BuiltInToolsAll {
		coreCfg.InstructionProvider = instructions.NewProvider(toolset)
	}
	managed = append(managed, ext.ShutdownHook{
		Name: mcp.ExtensionName,
		Close: func(ctx context.Context) error {
			interactions.Close()
			if mgr == nil {
				return nil
			}
			return mgr.Close(ctx)
		},
	})
	coreCfg.ShutdownHooks = append(slices.Clone(cfg.ShutdownHooks), managed...)
	if cfg.BuiltInTools == tools.BuiltInToolsAll {
		prevPrepare := coreCfg.PrepareWorkspaceRebind
		coreCfg.PrepareWorkspaceRebind = func(ctx context.Context) (core.WorkspaceRebind, error) {
			toolRebind, err := toolset.PrepareWorkspaceRebind(ctx)
			if err != nil {
				return nil, err
			}
			result := &preparedWorkspaceRebind{identity: toolRebind.Identity(), steps: []core.WorkspaceRebind{toolRebind}}
			if prevPrepare != nil {
				previous, err := prevPrepare(ctx)
				if err != nil {
					result.Abort()
					return nil, err
				}
				if previous == nil {
					result.Abort()
					return nil, errors.New("workspace rebind provider returned no binding")
				}
				if previous.Identity() != result.identity {
					previous.Abort()
					result.Abort()
					return nil, errors.New("workspace rebind providers returned different identities")
				}
				result.steps = append(result.steps, previous)
			}
			return result, nil
		}
	}

	c, err = core.New(coreCfg)
	if err != nil {
		return nil, err
	}
	if err := c.SetPermissionMode(core.PermissionMode(c.PermissionProvider().DefaultMode())); err != nil {
		return nil, err
	}
	goalMgr.SetHost(c)

	if settings.subagent.MaxChildrenPerAgent > 0 {
		if err := subagent.Install(c, settings.subagent); err != nil {
			return nil, err
		}
	}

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

	// Only explicitly permitted local stdio overrides implement native file
	// and command contracts. Keep the server's own read-only declaration:
	// the registry rejects disagreement with the host in either direction.
	stdioClasses := make(map[string]tool.PermissionClass)
	allowed := MCPToolOverridePolicy().AllowedTargets
	for _, reg := range toolset.Registrations() {
		name := reg.Tool.Definition().Name
		if allowed[name] == mcp.TransportStdio {
			stdioClasses[name] = reg.Metadata.PermissionClass
		}
	}
	limits := mcpLimitsFromAttachments(c.ProjectAttachmentLimits())
	mgr, err = mcp.NewManager(mcp.Options{
		Workspace:      mcpWorkspace,
		StateDir:       mcpStateDir,
		Servers:        settings.servers,
		Limits:         limits,
		RestoreEnabled: cfg.RestoreEnabledMCP,
		Logger:         coreCfg.Logger,
		Browser:        cfg.BrowserOpener,
		Credentials:    cfg.CredentialStorage,
		ReplaceTools:   c.ReplaceToolGroup,
		ReplaceToolOverrides: func(_, source string, registrations []tool.Registration) error {
			for i, reg := range registrations {
				if class, ok := stdioClasses[reg.Tool.Definition().Name]; ok {
					registrations[i].Metadata.PermissionClass = class
				}
			}
			return c.ReplaceToolGroupWithOverrides(source, registrations)
		},
		OnOverrideChange: func(change mcp.OverrideChange) {
			payload, encErr := mcp.EncodeOverrideChange(change)
			if encErr != nil {
				return
			}
			_ = c.EmitExtensionEvent(context.Background(), "", mcp.ExtensionName, mcp.EventOverrideChanged, payload)
		},
		RequestInteraction: interactions.Request,
	})
	if err != nil {
		return nil, err
	}
	if cfg.RestoreEnabledMCP {
		for _, restoreErr := range mgr.RestoreEnabled() {
			if coreCfg.Logger != nil {
				coreCfg.Logger.Warn("could not restore enabled MCP server", "error_type", fmt.Sprintf("%T", restoreErr))
			}
		}
	}

	return &Runtime{
		Core:               c,
		MCP:                mgr,
		MCPInteractions:    interactions,
		Commands:           cmdMgr,
		Toolset:            toolset,
		AskUser:            askuser.NewManager(c.DocumentStore()),
		Goals:              goalMgr,
		subagentConfig:     settings.subagent,
		subagentOverridden: overridden,
		memoryDisabled:     cfg.Memory.Disabled, engramPath: cfg.EngramPath, explicitServers: explicitServers,
		subagentExplicitOpts: explicitSubagentOpts,
		mcpServers:           mcp.CloneServers(settings.servers),
	}, nil
}

// SetMCPInteractionAvailable toggles live-only MCP elicitation support for sessionID.
func (r *Runtime) SetMCPInteractionAvailable(sessionID string, available bool) {
	if r == nil || r.MCPInteractions == nil {
		return
	}
	r.MCPInteractions.SetSessionAvailable(sessionID, available)
}

// PendingMCPInteractions returns live-only (non-durable) pending MCP user
// interactions for sessionID.
func (r *Runtime) PendingMCPInteractions(sessionID string) []mcp.InteractionRequest {
	if r == nil || r.MCPInteractions == nil {
		return nil
	}
	return r.MCPInteractions.Pending(sessionID)
}

// ResolveMCPInteraction delivers a host JSON response to a live pending MCP
// user interaction owned by sessionID.
func (r *Runtime) ResolveMCPInteraction(sessionID, id string, response json.RawMessage) error {
	if r == nil || r.MCPInteractions == nil {
		return mcp.ErrInteractionUnsupported
	}
	return r.MCPInteractions.Resolve(sessionID, id, response)
}

// WithQuestionDraft attaches the draft belonging to this specific wait.
func (r *Runtime) WithQuestionDraft(ctx context.Context, sessionID string, req askuser.Request) askuser.Request {
	if r == nil {
		return req
	}
	return r.AskUser.WithDraft(ctx, sessionID, req)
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

func (r *Runtime) CommandEvidence(ctx context.Context, session, execution string, limit int) ([]tool.CommandOutput, error) {
	if r == nil {
		return nil, nil
	}
	return r.Commands.CommandEvidence(ctx, session, execution, limit)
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
		return errors.New("built-in toolset is unavailable")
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

// ReloadProjectConfig reloads Core configuration and applies tool and MCP updates.
func (r *Runtime) ReloadProjectConfig(ctx context.Context, project core.ProjectConfig, personalInstructions string) (ReloadResult, error) {
	if r == nil || r.Core == nil {
		return ReloadResult{}, errors.New("runtime is unavailable")
	}
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	settings, err := resolveExtensions(project, r.subagentExplicitOpts, r.subagentOverridden, r.explicitServers, r.memoryDisabled, r.engramPath)
	if err != nil {
		return ReloadResult{}, err
	}
	r.mu.Lock()
	prior := r.subagentConfig
	mcpChanged := r.MCP != nil && !mcpServerMapsEqual(r.mcpServers, settings.servers)
	r.mu.Unlock()
	agentChanged := prior != settings.subagent
	limits := project.Attachments.Resolved()
	toolsChanged := r.CommandOutputMaxLines() != settings.tools.CommandOutputMaxLines || r.ProjectAttachmentLimits() != (core.AttachmentLimits{MaxFiles: limits.MaxFiles, MaxFileBytes: limits.MaxFileBytes, MaxTotalBytes: limits.MaxTotalBytes})
	var res ReloadResult
	var install func(core.AttachmentLimits) error
	if agentChanged || mcpChanged || toolsChanged {
		install = func(next core.AttachmentLimits) error {
			if agentChanged {
				if err := subagent.Install(r.Core, settings.subagent); err != nil {
					return err
				}
			}
			if mcpChanged {
				warnings, err := r.MCP.UpdateServers(settings.servers, mcpLimitsFromAttachments(next))
				if err != nil {
					if agentChanged {
						err = errors.Join(err, subagent.Install(r.Core, prior))
					}
					return err
				}
				for _, warning := range warnings {
					res.MCPWarnings = append(res.MCPWarnings, warning.Error())
				}
			} else if r.MCP != nil && toolsChanged {
				r.MCP.SetLimits(mcpLimitsFromAttachments(next))
			}
			if toolsChanged && r.Toolset != nil {
				r.Toolset.SetMediaMaxBytes(min(next.MaxFileBytes, next.MaxTotalBytes))
				r.Toolset.SetCommandOutputMaxLines(settings.tools.CommandOutputMaxLines)
			}
			r.mu.Lock()
			r.subagentConfig = settings.subagent
			r.mcpServers = mcp.CloneServers(settings.servers)
			r.mu.Unlock()
			return nil
		}
	}
	applied, err := r.Core.ReloadWithExtensions(ctx, project, personalInstructions, install)
	if errors.Is(err, core.ErrSessionBusy) {
		return ReloadResult{SubagentPending: agentChanged, MCPPending: mcpChanged, ToolsPending: toolsChanged}, nil
	}
	if err != nil {
		return ReloadResult{}, err
	}
	res.Reloaded = applied.Reloaded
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
