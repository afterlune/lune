package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sync"

	"github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/extensions/instructions"
	"github.com/afterlune/lune/app/extensions/mcp"
	"github.com/afterlune/lune/app/extensions/prompt"
	"github.com/afterlune/lune/app/extensions/subagent"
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
	// ShutdownHooks are caller-supplied cleanup callbacks run in LIFO order
	// after preset-managed resources (MCP, commands, toolset) close.
	// Note: caller hooks live in Config.ShutdownHooks.
	// SubagentOptions enables delegation and supplies defaults for extensions.subagent.
	SubagentOptions *subagent.Config
}

// ReloadResult reports what the application reloaded immediately and whether
// MCP or subagent updates are deferred until active tasks finish.
type ReloadResult struct {
	Reloaded        bool     `json:"reloaded"`
	MCPPending      bool     `json:"mcpPending,omitempty"`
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

	memoryDisabled       bool
	subagentExplicitOpts *subagent.Config
	mu                   sync.Mutex
	mcpServers           map[string]mcp.ServerConfig
}

type turnResolver struct{}

func (turnResolver) ValidateSessionSettings(settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) error {
	if err := plan.ValidateSessionExtensions(settings.Extensions); err != nil {
		return err
	}
	subagentSettings := settings
	if len(settings.Extensions) > 0 {
		subagentSettings.Extensions = maps.Clone(settings.Extensions)
		delete(subagentSettings.Extensions, plan.ExtensionKey)
	}
	return (subagent.OrchestratorResolver{}).ValidateSessionSettings(subagentSettings, defaults, profiles)
}

func (turnResolver) ResolveTurnSettings(settings core.SessionSettings, intent core.TurnSettingsIntent, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (core.ResolvedTurnSettings, error) {
	for key := range intent.Extensions {
		if key == goals.ExtensionName {
			if err := goals.ValidateTurn(intent.Extensions[key]); err != nil {
				return core.ResolvedTurnSettings{}, err
			}
			continue
		}
		if key != plan.ExtensionKey {
			return core.ResolvedTurnSettings{}, fmt.Errorf("unknown turn extension %q", key)
		}
	}
	active, err := plan.DecodeTurnExtensions(intent.Extensions)
	if err != nil {
		return core.ResolvedTurnSettings{}, err
	}
	if active && intent.ExecutionRole == "" {
		intent.ExecutionRole = "planning"
	}
	return (subagent.OrchestratorResolver{}).ResolveTurnSettings(settings, intent, defaults, profiles)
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
// by the application (mcp, tools, subagent).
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
	validators := ExtensionConfigValidators()
	for name, raw := range project.Extensions {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		v := validators[name]
		if v == nil {
			return fmt.Errorf("extension config %q is configured, but no extension handler is wired for it", name)
		}
		if err := v(raw); err != nil {
			return fmt.Errorf("validate extension config %q: %w", name, err)
		}
	}
	return nil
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

func resolveSubagent(raw json.RawMessage, defaults *subagent.Config, overridden bool) (subagent.Config, error) {
	raw = bytes.TrimSpace(raw)
	if overridden || defaults == nil && (len(raw) == 0 || string(raw) == "null") {
		return subagent.Config{}, nil
	}
	cfg, err := subagent.DecodeConfig(raw)
	if err != nil {
		return subagent.Config{}, err
	}
	if defaults != nil {
		if defaults.MaxDepth < 0 || defaults.MaxChildrenPerAgent < 0 {
			return subagent.Config{}, errors.New("invalid subagent limits")
		}
		if cfg.MaxDepth == 0 {
			cfg.MaxDepth = defaults.MaxDepth
		}
		if cfg.MaxChildrenPerAgent == 0 {
			cfg.MaxChildrenPerAgent = defaults.MaxChildrenPerAgent
		}
	}
	cfg.MaxDepth = cfg.EffectiveDepth()
	cfg.MaxChildrenPerAgent = cfg.EffectiveChildren()
	return cfg, nil
}

func registerSubagent(c *core.Core, cfg subagent.Config) error {
	var registrations []tool.Registration
	if cfg.MaxChildrenPerAgent > 0 {
		registrations = []tool.Registration{subagent.Registration(c, cfg)}
	}
	return c.ReplaceToolGroup("lune.subagent", registrations)
}

func commandScope(tools *tools.Toolset, manager *commands.Manager) ext.AttemptHook {
	return func(ctx context.Context, id string) (func(context.Context) error, error) {
		if err := manager.OpenScope(id, ctx); err != nil {
			return nil, err
		}
		return func(cleanup context.Context) error {
			tools.ForgetEnvironment(id)
			return manager.StopScope(cleanup, id, "")
		}, nil
	}
}

// New constructs a Core runtime wired with built-in tools, command management,
// and the MCP manager.
//
// Any shutdown hook supplied in cfg.ShutdownHooks stays ahead of the command,
// toolset, and MCP hooks so Core's LIFO close shuts down MCP, commands, and
// toolset before storage and locks.
func New(cfg Config) (*Runtime, error) {
	var rawServers map[string]mcp.ServerConfig
	if cfg.MCPServers != nil {
		rawServers = mcp.CloneServers(cfg.MCPServers)
	} else if cfg.ProjectConfig != nil {
		var err error
		rawServers, err = MCPServersFromProject(*cfg.ProjectConfig)
		if err != nil {
			return nil, err
		}
	}
	resolvedServers := mcp.ResolveServers(rawServers, cfg.Memory.Disabled)

	coreCfg := cfg.Config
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

	var mediaMaxBytes int64
	var commandOutputMaxLines int
	if cfg.ProjectConfig != nil {
		mediaMaxBytes = cfg.ProjectConfig.Attachments.MediaMaxBytes()
		toolCfg, err := ToolConfigFromProject(*cfg.ProjectConfig)
		if err != nil {
			return nil, err
		}
		commandOutputMaxLines = toolCfg.CommandOutputMaxLines
	}

	toolset, err := tools.NewToolset(tools.ToolsetOptions{
		Workspace:             workspace,
		StateDir:              coreCfg.StateDir,
		BuiltIns:              cfg.BuiltInTools,
		CommandExecutor:       executor,
		SandboxHelperPath:     cfg.SandboxHelperPath,
		CommandToolchainPaths: cfg.CommandToolchainPaths,
		AllowLocalCommands:    cfg.AllowLocalCommand,
		MediaMaxBytes:         mediaMaxBytes,
		CommandOutputMaxLines: commandOutputMaxLines,
	})
	if err != nil {
		return nil, err
	}
	coreCfg.PermissionPolicy = toolset.PermissionPolicy(coreCfg.PermissionPolicy)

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
		coreCfg.AttemptHooks = append(slices.Clone(coreCfg.AttemptHooks), commandScope(toolset, cmdMgr))
	}

	// Merge built-in tools ahead of caller-supplied overrides (deduplicating by name).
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
	if reg := goalMgr.Store().Registration(); !overrideNames[reg.Tool.Definition().Name] {
		mergedTools = append(mergedTools, reg)
	}
	mergedTools = append(mergedTools, coreCfg.Tools...)
	coreCfg.Tools = mergedTools

	validators := ExtensionConfigValidators()
	for name, fn := range coreCfg.ExtensionConfigValidators {
		validators[name] = fn
	}
	coreCfg.ExtensionConfigValidators = validators

	var mgr *mcp.Manager
	interactions := mcp.NewInteractionBroker(nil)
	if coreCfg.SessionSettingsResolver == nil {
		coreCfg.SessionSettingsResolver = turnResolver{}
	}
	coreCfg.ContextContributors = append(slices.Clone(coreCfg.ContextContributors), prompt.Contributor{
		Tools:            toolset,
		Permissions:      coreCfg.PermissionProvider,
		AdvisoryReadOnly: toolset.SupportsAdvisoryReadOnly(),
	}, plan.Contributor{}, goals.Contributor{Store: goalMgr.Store()})
	coreCfg.CompletionHooks = append(slices.Clone(coreCfg.CompletionHooks), func(ctx context.Context, in core.CompletionInput) (*core.CompletionChange, error) {
		return goalMgr.CompleteTurn(ctx, in, !plan.IsActive(in.Extensions))
	})
	if coreCfg.InstructionProvider == nil && cfg.BuiltInTools == tools.BuiltInToolsAll {
		coreCfg.InstructionProvider = instructions.NewProvider(toolset)
	}
	hooks := slices.Clone(cfg.ShutdownHooks)
	hooks = append(hooks, ext.ShutdownHook{Name: toolset.Name(), Close: toolset.Close})
	if cmdMgr != nil {
		hooks = append(hooks, ext.ShutdownHook{Name: "lune.commands", Close: cmdMgr.Close})
	}
	hooks = append(hooks, ext.ShutdownHook{
		Name: mcp.ExtensionName,
		Close: func(ctx context.Context) error {
			interactions.Close()
			if mgr == nil {
				return nil
			}
			return mgr.Close(ctx)
		},
	})
	coreCfg.ShutdownHooks = hooks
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

	c, err := core.New(coreCfg)
	if err != nil {
		if cmdMgr != nil {
			_ = cmdMgr.Close(context.Background())
		}
		_ = toolset.Close(context.Background())
		return nil, err
	}
	if err := c.SetPermissionMode(core.PermissionMode(c.PermissionProvider().DefaultMode())); err != nil {
		_ = c.Close(context.Background())
		return nil, err
	}
	goalMgr.SetHost(c)

	if cfg.ProjectConfig == nil {
		if rawTools, ok := c.ExtensionConfig(tools.ConfigKey); ok {
			if toolCfg, decErr := tools.DecodeConfig(rawTools); decErr == nil {
				toolset.SetCommandOutputMaxLines(toolCfg.CommandOutputMaxLines)
			}
		}
		if cfg.MCPServers == nil {
			if rawMCP, ok := c.ExtensionConfig(mcp.ConfigKey); ok {
				if decoded, decErr := mcp.DecodeServers(rawMCP, MCPToolOverridePolicy()); decErr == nil {
					resolvedServers = mcp.ResolveServers(decoded, cfg.Memory.Disabled)
				}
			}
		}
	}

	explicitSubagentOpts := cfg.SubagentOptions
	if explicitSubagentOpts != nil {
		copied := *explicitSubagentOpts
		explicitSubagentOpts = &copied
	}
	rawSubagent, _ := c.ExtensionConfig(subagent.ConfigKey)
	overridden := overrideNames[subagent.ToolName]
	subagentCfg, err := resolveSubagent(rawSubagent, explicitSubagentOpts, overridden)
	if err == nil && subagentCfg.MaxChildrenPerAgent > 0 {
		err = registerSubagent(c, subagentCfg)
	}
	if err != nil {
		_ = c.Close(context.Background())
		return nil, err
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

	limits := mcpLimitsFromAttachments(c.ProjectAttachmentLimits())
	mgr, err = mcp.NewManager(mcp.Options{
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
		_ = c.Close(context.Background())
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
		Core:                 c,
		MCP:                  mgr,
		MCPInteractions:      interactions,
		Commands:             cmdMgr,
		Toolset:              toolset,
		AskUser:              askuser.NewManager(c.DocumentStore()),
		Goals:                goalMgr,
		subagentConfig:       subagentCfg,
		subagentOverridden:   overridden,
		memoryDisabled:       cfg.Memory.Disabled,
		subagentExplicitOpts: explicitSubagentOpts,
		mcpServers:           mcp.CloneServers(resolvedServers),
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
	toolCfg, err := ToolConfigFromProject(project)
	if err != nil {
		return ReloadResult{}, err
	}
	next, err := resolveSubagent(project.Extensions[subagent.ConfigKey], r.subagentExplicitOpts, r.subagentOverridden)
	if err != nil {
		return ReloadResult{}, err
	}
	rawMCP, err := MCPServersFromProject(project)
	if err != nil {
		return ReloadResult{}, err
	}
	coreRes, err := r.Core.ReloadProjectConfig(ctx, project, personalInstructions)
	if err != nil {
		return ReloadResult{}, err
	}
	res := ReloadResult{Reloaded: coreRes.Reloaded}
	if r.Toolset != nil {
		r.Toolset.SetMediaMaxBytes(project.Attachments.MediaMaxBytes())
		r.Toolset.SetCommandOutputMaxLines(toolCfg.CommandOutputMaxLines)
	}
	if r.SubagentConfig() != next {
		lockEntered := false
		lockErr := r.Core.WithIdleRuntimeConfigLock("update subagent configuration", func() error {
			lockEntered = true
			if err := registerSubagent(r.Core, next); err != nil {
				return err
			}
			r.mu.Lock()
			r.subagentConfig = next
			r.mu.Unlock()
			return nil
		})
		if lockErr != nil {
			if lockEntered {
				return ReloadResult{}, lockErr
			}
			res.SubagentPending = true
		}
	}
	if r.MCP == nil {
		return res, nil
	}
	nextMCP := mcp.ResolveServers(rawMCP, r.memoryDisabled)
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
