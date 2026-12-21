package coding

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
	"strings"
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
	codingworkspace "github.com/afterlune/lune/ext/coding/workspace"
	"github.com/afterlune/lune/ext/mcp"
	"github.com/afterlune/lune/ext/team"
	"github.com/afterlune/lune/ext/workflow/askuser"
	"github.com/afterlune/lune/ext/workflow/goals"
	"github.com/afterlune/lune/ext/workflow/plan"
)

// Config configures a coding Runtime.
type Config struct {
	core.Config
	// SandboxHelperPath optionally selects the command sandbox companion binary.
	SandboxHelperPath string
	// AllowLocalCommand explicitly permits unisolated local command execution.
	AllowLocalCommand bool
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
	// ShutdownHooks are caller-supplied cleanup callbacks run in LIFO order
	// after preset-managed resources (MCP, commands, toolset) close.
	// Note: caller hooks live in Config.ShutdownHooks.
	// TeamOptions optionally enables the external delegate_team tool runner.
	TeamOptions *team.Options
}

// ReloadResult reports what preset/coding reloaded immediately and whether
// MCP or team updates are deferred until active tasks finish.
type ReloadResult struct {
	Reloaded    bool     `json:"reloaded"`
	MCPPending  bool     `json:"mcpPending,omitempty"`
	TeamPending bool     `json:"teamPending,omitempty"`
	MCPWarnings []string `json:"mcpWarnings,omitempty"`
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

// Runtime embeds *core.Core and owns the externalized coding tools, command
// manager, and MCP manager lifecycles.
type Runtime struct {
	*core.Core
	MCP             *mcp.Manager
	MCPInteractions *mcp.InteractionBroker
	Commands        *commands.Manager
	Toolset         *tools.Toolset
	AskUser         *askuser.Manager
	Goals           *goals.Manager
	Team            *team.Runner

	memoryDisabled   bool
	teamExplicitOpts *team.Options
	teamProfiles     []string
	teamParallel     int
	mu               sync.Mutex
	mcpServers       map[string]mcp.ServerConfig
}

type codingTurnResolver struct{}

func (codingTurnResolver) ValidateSessionSettings(settings core.SessionSettings, defaults core.ContextDefaults, profiles map[string]core.ModelOption) error {
	if err := plan.ValidateSessionExtensions(settings.Extensions); err != nil {
		return err
	}
	teamSettings := settings
	if len(settings.Extensions) > 0 {
		teamSettings.Extensions = maps.Clone(settings.Extensions)
		delete(teamSettings.Extensions, plan.ExtensionKey)
	}
	return (team.OrchestratorResolver{}).ValidateSessionSettings(teamSettings, defaults, profiles)
}

func (codingTurnResolver) ResolveTurnSettings(settings core.SessionSettings, intent core.TurnSettingsIntent, defaults core.ContextDefaults, profiles map[string]core.ModelOption) (core.ResolvedTurnSettings, error) {
	for key := range intent.Extensions {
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
	return (team.OrchestratorResolver{}).ResolveTurnSettings(settings, intent, defaults, profiles)
}

// MCPToolOverridePolicy returns the coding toolset's allowed MCP override targets
// and atomic override groups.
func MCPToolOverridePolicy() *mcp.OverridePolicy {
	return &mcp.OverridePolicy{
		AllowedTargets: map[string]mcp.Transport{
			"web_search":     "",
			"web_fetch":      "",
			"command":        mcp.TransportStdio,
			"command_status": mcp.TransportStdio,
			"command_stop":   mcp.TransportStdio,
			"list_dir":       mcp.TransportStdio,
			"glob":           mcp.TransportStdio,
			"grep":           mcp.TransportStdio,
			"read_file":      mcp.TransportStdio,
			"read_image":     mcp.TransportStdio,
			"write_file":     mcp.TransportStdio,
			"edit_file":      mcp.TransportStdio,
		},
		AtomicGroups: [][]string{
			{"command", "command_status", "command_stop"},
		},
	}
}

// ExtensionConfigValidators returns validators for all extension sections owned
// by the coding preset (mcp, coding, team).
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
		team.ConfigKey: func(raw json.RawMessage) error {
			_, err := team.DecodeConfig(raw)
			return err
		},
	}
}

// ValidateProjectExtensions validates all coding-preset extension sections on project.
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

// CodingConfigFromProject decodes coding toolset configuration from project.Extensions["coding"].
func CodingConfigFromProject(project core.ProjectConfig) (tools.Config, error) {
	if project.Extensions == nil {
		return tools.Config{}, nil
	}
	return tools.DecodeConfig(project.Extensions[tools.ConfigKey])
}

// TeamConfigFromProject decodes team configuration from project.Extensions["team"].
func TeamConfigFromProject(project core.ProjectConfig) (team.Config, error) {
	if project.Extensions == nil {
		return team.Config{}, nil
	}
	return team.DecodeConfig(project.Extensions[team.ConfigKey])
}

// TeamConfig returns the active team extension configuration applied to the
// running team runner. It returns the zero value when no team runner is active.
func (r *Runtime) TeamConfig() team.Config {
	if r == nil {
		return team.Config{}
	}
	r.mu.Lock()
	runner := r.Team
	r.mu.Unlock()
	if runner == nil {
		return team.Config{}
	}
	return runner.Config()
}

func cloneTeamOptions(src *team.Options) *team.Options {
	if src == nil {
		return nil
	}
	copied := *src
	if src.Profiles != nil {
		copied.Profiles = slices.Clone(src.Profiles)
	}
	return &copied
}

func resolveEffectiveTeamOptions(explicit *team.Options, teamCfg team.Config, maxParallel int, profiles []string, c *core.Core) team.Options {
	var opts team.Options
	if explicit != nil {
		opts = *cloneTeamOptions(explicit)
		if teamCfg.MaxChildrenPerAgent > 0 {
			opts.MaxChildren = teamCfg.MaxChildrenPerAgent
		}
		if teamCfg.MaxDepth > 0 {
			opts.MaxDepth = teamCfg.MaxDepth
		}
		if opts.MaxDepth <= 0 {
			opts.MaxDepth = team.DefaultMaxDepth
		}
	} else {
		opts.MaxChildren = teamCfg.MaxChildrenPerAgent
		opts.MaxDepth = teamCfg.EffectiveDepth()
	}
	if opts.MaxParallel == 0 {
		opts.MaxParallel = maxParallel
	}
	if len(opts.Profiles) == 0 {
		opts.Profiles = slices.Clone(profiles)
	}
	if !opts.AsyncDispatch && opts.RunMember == nil {
		opts.RunMember = coreTeamMemberRunner(c)
	}
	return opts
}

func sortedStringsEqual(a, b []string) bool {
	ca := slices.Clone(a)
	cb := slices.Clone(b)
	slices.Sort(ca)
	slices.Sort(cb)
	return slices.Equal(ca, cb)
}

func hasNonNullExtension(extensions map[string]json.RawMessage, key string) bool {
	if len(extensions) == 0 {
		return false
	}
	trimmed := bytes.TrimSpace(extensions[key])
	return len(trimmed) > 0 && string(trimmed) != "null"
}

func modelProfileIDs(c *core.Core) []string {
	if c == nil {
		return nil
	}
	options := c.ListModelProfiles()
	ids := make([]string, 0, len(options))
	for _, opt := range options {
		ids = append(ids, opt.Profile)
	}
	return ids
}

func modelOptionsMap(c *core.Core) map[string]core.ModelOption {
	if c == nil {
		return nil
	}
	options := c.ListModelProfiles()
	out := make(map[string]core.ModelOption, len(options))
	for _, opt := range options {
		out[opt.Profile] = opt
	}
	return out
}

func extractAssistantText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var items []struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(trimmed, &items) == nil {
		var parts []string
		for _, item := range items {
			if item.Role != "" && item.Role != "assistant" {
				continue
			}
			for _, part := range item.Content {
				if part.Text != "" {
					parts = append(parts, part.Text)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	var direct string
	if json.Unmarshal(trimmed, &direct) == nil {
		return direct
	}
	return string(trimmed)
}

func coreTeamMemberRunner(c *core.Core) team.MemberRunner {
	return func(ctx context.Context, mode string, assignment team.Assignment) (team.MemberResult, error) {
		result := team.MemberResult{ID: assignment.ID, Model: assignment.Model, ContextMode: mode}
		if c == nil {
			return result, errors.New("core is unavailable")
		}
		identity := tool.CallIdentityFromContext(ctx)
		var parentSettings core.SessionSettings
		hasParent := false
		if identity.SessionID != "" {
			if parent, err := c.GetSession(ctx, identity.SessionID); err == nil {
				parentSettings = parent.Settings
				hasParent = true
			}
		}
		var child core.Session
		var err error
		if mode == team.DispatchFork && identity.SessionID != "" {
			child, err = c.ForkSession(ctx, identity.SessionID)
		} else {
			child, err = c.CreateSession(ctx, json.RawMessage("null"))
		}
		if err != nil {
			return result, err
		}
		defer func() {
			_ = c.DeleteSession(context.WithoutCancel(ctx), child.ID)
		}()
		settings := child.Settings
		if assignment.Model != "" {
			settings.ModelProfile = assignment.Model
		}
		if hasParent {
			if sub, ok, subErr := team.ResolveSubagentRole(parentSettings, c.ProjectContextDefaults(), modelOptionsMap(c)); subErr == nil && ok {
				if assignment.Model == "" && sub.Profile != "" {
					settings.ModelProfile = sub.Profile
					result.Model = sub.Profile
				}
				if sub.Effort != "" {
					settings.ReasoningEffort = sub.Effort
				}
				result.Provider = sub.Provider
			}
		}
		_ = c.SetSessionSettings(ctx, child.ID, settings)
		input, err := core.NewTaskInput(assignment.Task)
		if err != nil {
			return result, err
		}
		res, err := c.RunTask(ctx, core.TaskRequest{
			SessionID:              child.ID,
			Input:                  input,
			NoInteractiveDecisions: true,
		})
		if err != nil {
			return result, err
		}
		result.Text = extractAssistantText(res.Response)
		return result, nil
	}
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
		canonical, err := codingworkspace.CanonicalPath(workspace)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace: %w", err)
		}
		workspace = canonical
		coreCfg.Workspace = canonical
		if coreCfg.WorkspaceIdentity == "" && coreCfg.WorkspaceIdentityResolver == nil {
			identityWorkspace := canonical
			if _, err := codingworkspace.FilesystemIdentity(identityWorkspace); err != nil {
				return nil, fmt.Errorf("identify workspace: %w", err)
			}
			coreCfg.WorkspaceIdentityResolver = func() (string, error) {
				return codingworkspace.FilesystemIdentity(identityWorkspace)
			}
		}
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
		codingCfg, err := CodingConfigFromProject(*cfg.ProjectConfig)
		if err != nil {
			return nil, err
		}
		commandOutputMaxLines = codingCfg.CommandOutputMaxLines
	}

	toolset, err := tools.NewToolset(tools.ToolsetOptions{
		Workspace:             workspace,
		StateDir:              coreCfg.StateDir,
		BuiltIns:              cfg.BuiltInTools,
		CommandExecutor:       executor,
		SandboxHelperPath:     cfg.SandboxHelperPath,
		CommandToolchainPaths: cfg.CommandToolchainPaths,
		AllowLocalCommands:    cfg.AllowLocalCommand,
		ImageMaxBytes:         imageMaxBytes,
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
	var teamCfg team.Config
	hasTeamConfig := false
	if cfg.ProjectConfig != nil && hasNonNullExtension(cfg.ProjectConfig.Extensions, team.ConfigKey) {
		teamCfg, err = TeamConfigFromProject(*cfg.ProjectConfig)
		if err != nil {
			if cmdMgr != nil {
				_ = cmdMgr.Close(context.Background())
			}
			_ = toolset.Close(context.Background())
			return nil, err
		}
		hasTeamConfig = true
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
		coreCfg.SessionSettingsResolver = codingTurnResolver{}
	}
	coreCfg.ContextContributors = append(slices.Clone(coreCfg.ContextContributors), prompt.Contributor{}, plan.Contributor{}, goals.Contributor{Store: goalMgr.Store()})
	coreCfg.TurnObservers = append(slices.Clone(coreCfg.TurnObservers), goalMgr)
	if coreCfg.InstructionProvider == nil && cfg.BuiltInTools == tools.BuiltInToolsAll {
		coreCfg.InstructionProvider = instructions.NewProvider(toolset)
	}
	hooks := slices.Clone(cfg.ShutdownHooks)
	hooks = append(hooks, ext.ShutdownHook{Name: toolset.Name(), Close: toolset.Close})
	if cmdMgr != nil {
		hooks = append(hooks, ext.ShutdownHook{Name: "lune.coding.commands", Close: cmdMgr.Close})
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
	if err := c.SetPermissionMode(core.PermissionWorkspace); err != nil {
		_ = c.Close(context.Background())
		return nil, err
	}
	goalMgr.SetHost(c)

	if cfg.ProjectConfig == nil {
		if rawCoding, ok := c.ExtensionConfig(tools.ConfigKey); ok {
			if codingCfg, decErr := tools.DecodeConfig(rawCoding); decErr == nil {
				toolset.SetCommandOutputMaxLines(codingCfg.CommandOutputMaxLines)
			}
		}
		if cfg.ProjectConfig == nil {
			if rawTeam, ok := c.ExtensionConfig(team.ConfigKey); ok && hasNonNullExtension(map[string]json.RawMessage{team.ConfigKey: rawTeam}, team.ConfigKey) {
				if decoded, decErr := team.DecodeConfig(rawTeam); decErr == nil {
					teamCfg = decoded
					hasTeamConfig = true
				}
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

	var teamRunner *team.Runner
	explicitTeamOpts := cloneTeamOptions(cfg.TeamOptions)
	var appliedTeamProfiles []string
	var appliedTeamParallel int
	if explicitTeamOpts != nil || hasTeamConfig {
		opts := resolveEffectiveTeamOptions(explicitTeamOpts, teamCfg, c.MaxParallelAgents(), modelProfileIDs(c), c)
		var teamErr error
		teamRunner, teamErr = team.NewRunner(opts)
		if teamErr != nil {
			_ = c.Close(context.Background())
			return nil, teamErr
		}
		appliedTeamProfiles = slices.Clone(opts.Profiles)
		appliedTeamParallel = opts.MaxParallel
		if !overrideNames[team.ToolName] {
			if err := c.ReplaceToolGroup("lune.team", []tool.Registration{teamRunner.Registration()}); err != nil {
				_ = c.Close(context.Background())
				return nil, err
			}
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
		Core:             c,
		MCP:              mgr,
		MCPInteractions:  interactions,
		Commands:         cmdMgr,
		Toolset:          toolset,
		AskUser:          askuser.NewManager(c.DocumentStore()),
		Goals:            goalMgr,
		Team:             teamRunner,
		memoryDisabled:   cfg.Memory.Disabled,
		teamExplicitOpts: explicitTeamOpts,
		teamProfiles:     appliedTeamProfiles,
		teamParallel:     appliedTeamParallel,
		mcpServers:       mcp.CloneServers(resolvedServers),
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
func (r *Runtime) ReloadProjectConfig(ctx context.Context, project core.ProjectConfig, personalInstructions string) (ReloadResult, error) {
	if r == nil || r.Core == nil {
		return ReloadResult{}, errors.New("runtime is unavailable")
	}
	codingCfg, err := CodingConfigFromProject(project)
	if err != nil {
		return ReloadResult{}, err
	}
	teamCfg, err := TeamConfigFromProject(project)
	if err != nil {
		return ReloadResult{}, err
	}
	hasTeamConfig := hasNonNullExtension(project.Extensions, team.ConfigKey)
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
		r.Toolset.SetImageMaxBytes(project.Attachments.ImageMaxBytes())
		r.Toolset.SetCommandOutputMaxLines(codingCfg.CommandOutputMaxLines)
	}
	profiles := modelProfileIDs(r.Core)
	maxParallel := r.Core.MaxParallelAgents()
	r.mu.Lock()
	currentTeam := r.Team
	explicitOpts := cloneTeamOptions(r.teamExplicitOpts)
	prevProfiles := slices.Clone(r.teamProfiles)
	prevParallel := r.teamParallel
	r.mu.Unlock()

	wantActive := explicitOpts != nil || hasTeamConfig
	effOpts := resolveEffectiveTeamOptions(explicitOpts, teamCfg, maxParallel, profiles, r.Core)
	effCfg := team.Config{MaxChildrenPerAgent: effOpts.MaxChildren, MaxDepth: effOpts.MaxDepth}
	teamChanged := wantActive != (currentTeam != nil)
	if !teamChanged && wantActive && currentTeam != nil {
		teamChanged = currentTeam.Config() != effCfg ||
			prevParallel != effOpts.MaxParallel ||
			!sortedStringsEqual(prevProfiles, effOpts.Profiles)
	}
	if teamChanged {
		lockEntered := false
		lockErr := r.Core.WithIdleRuntimeConfigLock("update team configuration", func() error {
			lockEntered = true
			switch {
			case currentTeam != nil && wantActive:
				currentTeam.UpdateConfig(effCfg, effOpts.MaxParallel, effOpts.Profiles)
				if err := r.Core.ReplaceToolGroup("lune.team", []tool.Registration{currentTeam.Registration()}); err != nil {
					return err
				}
				r.mu.Lock()
				r.teamProfiles = slices.Clone(effOpts.Profiles)
				r.teamParallel = effOpts.MaxParallel
				r.mu.Unlock()
			case currentTeam == nil && wantActive:
				runner, teamErr := team.NewRunner(effOpts)
				if teamErr != nil {
					return teamErr
				}
				if err := r.Core.ReplaceToolGroup("lune.team", []tool.Registration{runner.Registration()}); err != nil {
					return err
				}
				r.mu.Lock()
				r.Team = runner
				r.teamProfiles = slices.Clone(effOpts.Profiles)
				r.teamParallel = effOpts.MaxParallel
				r.mu.Unlock()
			case currentTeam != nil && !wantActive:
				if err := r.Core.ReplaceToolGroup("lune.team", nil); err != nil {
					return err
				}
				r.mu.Lock()
				r.Team = nil
				r.teamProfiles = nil
				r.teamParallel = 0
				r.mu.Unlock()
			}
			return nil
		})
		if lockErr != nil {
			if lockEntered {
				return ReloadResult{}, lockErr
			}
			res.TeamPending = true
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

var _ = json.RawMessage{}
