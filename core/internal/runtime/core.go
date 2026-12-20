// Package runtime implements the embedded agent runtime exposed by Core.
package runtime

import (
	"context"
	"errors"
	"fmt"
	profiles "github.com/afterlune/lune/core/permissions"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	"github.com/afterlune/lune/core/internal/cachewire"
	commandruntime "github.com/afterlune/lune/core/internal/command"
	projectconfig "github.com/afterlune/lune/core/internal/config"
	sqlite "github.com/afterlune/lune/core/internal/graphsqlite"
	"github.com/afterlune/lune/core/internal/mcpapi"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/session"
	"github.com/afterlune/lune/core/internal/stateformat"
	"github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/observe"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
	"github.com/afterlune/luneGraph/checkpoint"
)

type BuiltInToolSet = tool.BuiltInToolSet

const (
	BuiltInToolsAll  = tool.BuiltInToolsAll
	BuiltInToolsWeb  = tool.BuiltInToolsWeb
	BuiltInToolsNone = tool.BuiltInToolsNone
)

// Config constructs an embedded runtime. ProjectConfig, when supplied, is the
// complete project configuration and prevents config.json from being read.
// Without it, project settings are loaded from config.json. ModelConfig and
// MaxParallelAgents overlay the matching catalog and runtime values.
type Config struct {
	Workspace string
	StateDir  string
	// BuiltInTools selects which built-in tools Core registers. The empty
	// default preserves the full workspace coding + web toolset and requires a workspace.
	BuiltInTools BuiltInToolSet
	// ExclusiveState reserves StateDir for an independently managed Core process.
	ExclusiveState bool
	// Logger receives structured logs from this Core and its internal components.
	// When nil, New captures slog.Default() for the Core's lifetime.
	Logger            *slog.Logger
	ProjectConfig     *projectconfig.ProjectConfig
	ModelConfig       *publicmodel.Config
	MaxParallelAgents int
	// RestoreEnabledMCP restores and persists enabled MCP servers across Core
	// instances. Leave disabled when workspace configuration or state is
	// controlled by the project rather than the host.
	RestoreEnabledMCP bool
	// MCPFactory replaces the MCP manager supplied by the public constructor.
	MCPFactory       mcpapi.Factory
	ModelProviders   map[string]publicmodel.Provider
	ProtocolAdapters []publicmodel.ProtocolAdapter
	Tools            []publictool.Registration
	CommandExecutor  publictool.CommandExecutor
	Commands         CommandOptions
	// CommandToolchainPaths grants command sandboxes read and execute access to
	// host-owned toolchain directories. It is intentionally empty by default and
	// is not loaded from the shared ProjectConfig.
	CommandToolchainPaths []string
	// SandboxHelperPath optionally selects the lune-sandbox companion binary.
	// When empty, Core searches beside the host executable and then PATH.
	SandboxHelperPath string
	// Deprecated: local commands now always run through the kernel sandbox.
	AllowLocalCommand bool
	Execution         ExecutionOptions
	// PersonalInstructions supplies user-level guidance shared by this Core's sessions.
	// New tasks snapshot the text for recovery; changes require creating a new Core.
	PersonalInstructions string
	Memory               MemoryConfig
	// MaxConcurrentCallbacks caps callback work across all sessions in this Core.
	MaxConcurrentCallbacks int
	// BrowserOpener customizes how authorization and interaction URLs are opened.
	// When nil, Core defaults to the host operating system browser.
	BrowserOpener mcpapi.BrowserOpener
	// CredentialStorage customizes where OAuth credentials are saved and loaded.
	// When nil, Core defaults to the operating system keyring.
	CredentialStorage mcpapi.CredentialStorage

	// SessionStore overrides the durable session, queue, tool-invocation, and
	// runtime-event store. When nil, Core defaults to local SQLite in StateDir.
	SessionStore storage.SessionStore
	// GraphStore overrides the checkpoint backend. When nil, Core defaults to
	// local SQLite in StateDir.
	GraphStore storage.GraphStore
	// EventBroker overrides cross-instance live delta and durable wakeup
	// fan-out. When nil, Core uses process-local channels.
	EventBroker storage.EventBroker
	// LeaseGuard overrides local file locks for distributed session ownership.
	LeaseGuard storage.LeaseGuard
	// ControlChannel delivers cross-instance interrupt and queue wakeups.
	ControlChannel storage.ControlChannel
	// PermissionPolicy overrides built-in tool authorization decisions while
	// preserving durable approval continuations and session grants.
	PermissionPolicy   publictool.PermissionPolicy
	PermissionProvider profiles.Provider
	// ToolInterceptors wrap authorized tool executions inside Core's idempotency
	// boundary.
	ToolInterceptors []publictool.Interceptor
	// SubagentScheduler overrides subagent concurrency, routing, and optional
	// per-branch model providers.
	SubagentScheduler SubagentScheduler
	// ContextCompactor overrides context compaction (and optionally trigger thresholds).
	ContextCompactor ContextCompactor
	// InstructionProvider overrides workspace instruction discovery on task start and tool calls.
	InstructionProvider InstructionProvider
	// RuntimeContextBuilder overrides system prompt and runtime context assembly.
	RuntimeContextBuilder RuntimeContextBuilder
	// ModelRetryPolicy overrides model failure classification, backoff, and recovery pause rules.
	ModelRetryPolicy ModelRetryPolicy
	// Tracer receives zero-dependency kernel spans and metrics. Defaults to NoopTracer.
	Tracer observe.Tracer
	// Extensions lists optional lifecycle bundles installed on this Core.
	Extensions []ext.Extension
	// GraphExtensions augment the compiled luneGraph workflow.
	GraphExtensions []ext.GraphExtension
	// BeforeFinalizeHooks run when the model returns a final answer with no tool calls.
	BeforeFinalizeHooks []ext.BeforeFinalizeHook
	// TurnObservers receive durable turn lifecycle and usage callbacks.
	TurnObservers []ext.TurnObserver
	// ContextContributors contribute byte-stable prompt and developer context sections.
	ContextContributors []ext.ContextContributor
	// Require lists capabilities each replaceable slot must declare at startup.
	// A slot that cannot meet a requirement fails construction instead of
	// silently running degraded. Providers may declare capabilities with a
	// Capabilities() []Capability method.
	Require map[string][]Capability
}

// MemoryConfig controls workspace memory integration via the default engram MCP
// server. Memory is enabled by default; set Disabled to exclude the default
// engram MCP server.
type MemoryConfig struct {
	Disabled bool
}

type runtimeSnapshot struct {
	models                *model.ProviderCatalog
	team                  *teamExecutor
	attachmentLimits      projectconfig.AttachmentLimits
	taskDefaults          taskSettings
	executionDefaults     ExecutionOptions
	personalInstructions  string
	mcpServers            map[string]projectconfig.MCPServerConfig
	memoryDisabled        bool
	modelConfig           *publicmodel.Config
	resolvedModelConfig   model.Config
	modelProviders        map[string]publicmodel.Provider
	protocolAdapters      []publicmodel.ProtocolAdapter
	maxParallelAgents     int
	commandOutputMaxLines int
	hostExecution         ExecutionOptions
}

type Core struct {
	commands            *commandruntime.Manager
	logger              *slog.Logger
	cacheWire           cachewire.History
	workspace           string
	workspaceLess       bool
	stateDir            string
	registry            *tool.Registry
	runtime             *agentruntime.Responder
	configState         atomic.Pointer[runtimeSnapshot]
	mcpManager          mcpapi.Manager
	checkpoints         graphCheckpointStore
	sessions            storage.SessionStore
	ownCheckpoints      bool
	ownSessions         bool
	eventBroker         storage.EventBroker
	leaseGuard          storage.LeaseGuard
	controlChannel      storage.ControlChannel
	stopControl         func()
	subagentScheduler   SubagentScheduler
	compactor           ContextCompactor
	instructionProvider InstructionProvider
	contextBuilder      RuntimeContextBuilder
	retryPolicy         ModelRetryPolicy
	tracer              observe.Tracer
	beforeFinalizeHooks []ext.BeforeFinalizeHook
	turnObservers       []ext.TurnObserver
	contextContributors []ext.ContextContributor
	graphExtensions     []ext.GraphExtension
	installedExtensions []ext.Extension
	extensions          *extensionSet
	// configMu serializes ReloadConfig and initial snapshot transitions.
	configMu        sync.Mutex
	callbackLimiter *graph.Limiter
	// liveExecutions keeps warm Graph handles for Advance; checkpoints remain
	// the recovery source after process restart.
	liveExecutions map[string]*graph.Execution[agentgraph.State]
	sessionLocks   map[string]*sessionLockEntry
	stateLock      *session.FileLock

	mu                  sync.RWMutex
	goalMu              sync.Mutex
	goalSessions        map[string]goalSessionConfig
	goalRuns            map[string]goalExecution
	eventHubMu          sync.Mutex
	runtimeConfigMu     sync.RWMutex
	active              TaskState
	activeTasks         map[string]TaskState
	taskCancels         map[string]context.CancelFunc
	approvals           map[string]pendingApproval
	interactions        map[string]pendingInteraction
	interactiveSessions map[string]bool
	eventHubs           map[string]*sessionEventHub
	queueDraining       map[string]bool
	steeringExecutions  map[string]string
	queueMutationMu     sync.Mutex
	turnWaiters         map[string]chan turnResult
	executionRuns       map[string]chan struct{}
	interruptRequests   map[string]bool
	// finishingExecutions records whether cancellation was accepted before finishing.
	finishingExecutions   map[string]bool
	commandToolchainPaths []string
	queueDrainWG          sync.WaitGroup
	sessionOps            sync.WaitGroup
	closed                bool
	closing               bool
	preserveOnClose       bool
	shutdownDrainErr      error
	closeAttempt          chan struct{}
	closeDone             chan struct{}
	closeErr              error
}

// RegistryFactory creates a workspace registry with the supplied tools.
type RegistryFactory func(string, ...tool.RegistryOptions) (*tool.Registry, error)

func NewWithRegistry(config Config, registryFactory RegistryFactory) (_ *Core, err error) {
	factory := config.MCPFactory
	config.ProtocolAdapters = slices.Clone(config.ProtocolAdapters)
	config.ModelProviders = maps.Clone(config.ModelProviders)
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if config.Commands.Timeout < 0 || config.Commands.MaxConcurrent < 0 {
		return nil, errors.New("command limits must not be negative")
	}
	if err := validateExecutionOptions(config.Execution); err != nil {
		return nil, fmt.Errorf("invalid execution defaults: %w", err)
	}
	if config.MaxConcurrentCallbacks < 0 {
		return nil, errors.New("maximum concurrent callbacks must not be negative")
	}
	var callbackLimiter *graph.Limiter
	if config.MaxConcurrentCallbacks > 0 {
		callbackLimiter, err = graph.NewLimiter(config.MaxConcurrentCallbacks)
		if err != nil {
			return nil, fmt.Errorf("create callback limiter: %w", err)
		}
	}
	switch config.BuiltInTools {
	case BuiltInToolsAll, BuiltInToolsWeb, BuiltInToolsNone:
	default:
		return nil, fmt.Errorf("unsupported BuiltInTools %q", config.BuiltInTools)
	}
	hasWorkspace := config.BuiltInTools == BuiltInToolsAll || config.Workspace != ""
	workspace := config.Workspace
	if hasWorkspace {
		if workspace == "" {
			workspace, err = os.Getwd()
			if err != nil {
				return nil, fmt.Errorf("get workspace: %w", err)
			}
		}
		workspace, err = filepath.Abs(workspace)
		if err != nil {
			return nil, fmt.Errorf("resolve workspace: %w", err)
		}
	}
	config.CommandToolchainPaths, err = normalizeCommandToolchainPaths(config.CommandToolchainPaths)
	if err != nil {
		return nil, err
	}
	needsDiskState := config.StateDir != "" || config.SessionStore == nil || config.GraphStore == nil || config.LeaseGuard == nil
	stateDir := config.StateDir
	if stateDir == "" {
		if hasWorkspace {
			stateDir = filepath.Join(workspace, ".lune")
		} else if needsDiskState {
			return nil, errors.New("StateDir is required when running without a workspace unless custom SessionStore, GraphStore, and LeaseGuard are provided")
		}
	}
	if stateDir != "" {
		stateDir, err = filepath.Abs(stateDir)
		if err != nil {
			return nil, fmt.Errorf("resolve state directory: %w", err)
		}
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			return nil, fmt.Errorf("create state directory: %w", err)
		}
	}
	extensions, err := newExtensionSet(config)
	if err != nil {
		return nil, err
	}
	executor, hasExecutor := extensions.executor.Get()
	if !hasExecutor {
		executor = tool.DefaultCommandExecutor(config.SandboxHelperPath, config.AllowLocalCommand)
		if err := extensions.provideDefaultExecutor(executor); err != nil {
			return nil, err
		}
	}
	config.CommandExecutor = executor
	leaseGuard, _ := extensions.lease.Get()
	var stateLock *session.FileLock
	if leaseGuard == nil && stateDir != "" {
		if config.ExclusiveState {
			stateLock, err = stateformat.OpenExclusive(stateDir)
			if err != nil {
				return nil, fmt.Errorf("reserve state directory exclusively: %w", err)
			}
		} else {
			stateLock, err = stateformat.Open(stateDir)
			if err != nil {
				return nil, err
			}
		}
	}
	keepStateLock := false
	defer func() {
		if !keepStateLock && stateLock != nil {
			_ = stateLock.Close()
		}
	}()
	configWorkspace := workspace
	if !hasWorkspace {
		configWorkspace = ""
	}
	projectConfig, err := projectconfig.LoadRegistered(configWorkspace, config.ModelConfig, config.ModelProviders, config.ProjectConfig, config.MaxParallelAgents, factory != nil)
	if err != nil {
		return nil, err
	}
	storageWorkspace := workspace
	if !hasWorkspace {
		storageWorkspace = stateDir
		if storageWorkspace == "" {
			storageWorkspace = "default"
		}
	}
	hostTools, err := tool.StartupToolRegistrations(config.Tools)
	if err != nil {
		return nil, err
	}
	registry, err := registryFactory(workspace, tool.RegistryOptions{
		Tools: hostTools, CommandExecutor: executor, StateDir: stateDir, AllowLocalCommands: config.AllowLocalCommand,
		SandboxHelperPath: config.SandboxHelperPath, CommandToolchainPaths: config.CommandToolchainPaths,
		ImageMaxBytes: projectConfig.Attachments.ImageMaxBytes(), CommandOutputMaxLines: projectConfig.Runtime.CommandOutputMaxLines, Logger: logger,
	})
	if err != nil {
		return nil, err
	}
	closeRegistry := true
	defer func() {
		if closeRegistry {
			_ = registry.Close()
		}
	}()
	resolvedModelConfig := projectConfig.ModelConfig()
	adapters := config.ProtocolAdapters
	models, err := model.NewProviderCatalogWithHostProviders(resolvedModelConfig, config.ModelProviders, adapters)
	if err != nil {
		return nil, err
	}
	checkpoints, hasCheckpoints := extensions.graph.Get()
	ownCheckpoints := false
	if !hasCheckpoints {
		sqliteCheckpoints, openErr := sqlite.Open[agentgraph.State](context.Background(), filepath.Join(stateDir, stateformat.CheckpointFile), checkpoint.JSON[agentgraph.State]{})
		if openErr != nil {
			return nil, fmt.Errorf("open task checkpoints: %w", openErr)
		}
		var defaultCheckpoints graphCheckpointStore = sqliteCheckpoints
		if err := provide(extensions.graph, "default", defaultCheckpoints, "durable"); err != nil {
			_ = sqliteCheckpoints.Close()
			return nil, err
		}
		checkpoints, _ = extensions.graph.Get()
		ownCheckpoints = true
	}
	closeCheckpoints := ownCheckpoints
	defer func() {
		if closeCheckpoints && checkpoints != nil {
			_ = checkpoints.Close()
		}
	}()
	sessions, hasSessions := extensions.sessions.Get()
	ownSessions := false
	if !hasSessions {
		sqliteSessions, openErr := session.Open(filepath.Join(stateDir, "sessions.db"))
		if openErr != nil {
			return nil, openErr
		}
		var defaultSessions storage.SessionStore = sqliteSessions
		if err := provide(extensions.sessions, "default", defaultSessions, "durable"); err != nil {
			_ = sqliteSessions.Close()
			return nil, err
		}
		sessions, _ = extensions.sessions.Get()
		ownSessions = true
	}
	closeSessions := ownSessions
	defer func() {
		if closeSessions && sessions != nil {
			_ = sessions.Close()
		}
	}()
	executionDefaults := config.Execution
	if executionDefaults.MaxTeamChildrenPerAgent == 0 {
		executionDefaults.MaxTeamChildrenPerAgent = projectConfig.Runtime.MaxTeamChildrenPerAgent
	}
	if executionDefaults.MaxTeamChildrenPerAgent == 0 {
		executionDefaults.MaxTeamChildrenPerAgent = agentgraph.DefaultMaxTeamChildrenPerAgent
	}
	if executionDefaults.MaxTeamDepth == 0 {
		executionDefaults.MaxTeamDepth = projectConfig.Runtime.MaxTeamDepth
	}
	if executionDefaults.MaxTeamDepth == 0 {
		executionDefaults.MaxTeamDepth = agentgraph.DefaultMaxTeamDepth
	}
	if err := extensions.checkRequirements(config.Require); err != nil {
		return nil, err
	}
	eventBroker, _ := extensions.broker.Get()
	controlChannel, _ := extensions.control.Get()
	provider, _ := extensions.profiles.Get()
	if err := profiles.Validate(provider); err != nil {
		return nil, err
	}
	registry.SetPermissionProvider(provider, config.PermissionProvider != nil)
	permissionPolicy, _ := extensions.permission.Get()
	scheduler, _ := extensions.scheduler.Get()
	compactor, _ := extensions.compactor.Get()
	instructionProvider, _ := extensions.instructions.Get()
	contextBuilder, _ := extensions.context.Get()
	retryPolicy, _ := extensions.retry.Get()
	tracer, _ := extensions.tracer.Get()
	if tracer == nil {
		tracer = observe.NoopTracer{}
	}

	c := &Core{
		logger:                logger,
		workspace:             storageWorkspace,
		workspaceLess:         !hasWorkspace,
		stateDir:              stateDir,
		stateLock:             stateLock,
		registry:              registry,
		checkpoints:           checkpoints,
		sessions:              sessions,
		ownCheckpoints:        ownCheckpoints,
		ownSessions:           ownSessions,
		eventBroker:           eventBroker,
		leaseGuard:            leaseGuard,
		controlChannel:        controlChannel,
		subagentScheduler:     scheduler,
		compactor:             compactor,
		instructionProvider:   instructionProvider,
		contextBuilder:        contextBuilder,
		retryPolicy:           retryPolicy,
		tracer:                tracer,
		beforeFinalizeHooks:   slices.Clone(config.BeforeFinalizeHooks),
		turnObservers:         slices.Clone(config.TurnObservers),
		contextContributors:   slices.Clone(config.ContextContributors),
		graphExtensions:       slices.Clone(config.GraphExtensions),
		extensions:            extensions,
		callbackLimiter:       callbackLimiter,
		liveExecutions:        make(map[string]*graph.Execution[agentgraph.State]),
		active:                TaskState{Status: TaskIdle},
		activeTasks:           make(map[string]TaskState),
		taskCancels:           make(map[string]context.CancelFunc),
		approvals:             make(map[string]pendingApproval),
		interactions:          make(map[string]pendingInteraction),
		interactiveSessions:   make(map[string]bool),
		eventHubs:             make(map[string]*sessionEventHub),
		queueDraining:         make(map[string]bool),
		steeringExecutions:    make(map[string]string),
		turnWaiters:           make(map[string]chan turnResult),
		executionRuns:         make(map[string]chan struct{}),
		interruptRequests:     make(map[string]bool),
		sessionLocks:          make(map[string]*sessionLockEntry),
		commandToolchainPaths: config.CommandToolchainPaths,
	}
	if err := c.configureCommands(config); err != nil {
		return nil, err
	}
	attachmentLimits := projectConfig.Attachments
	var mcpServers map[string]projectconfig.MCPServerConfig
	if factory != nil {
		mcpServers = resolveMCPServers(projectConfig.MCPServers, config.Memory.Disabled)
	}
	team := &teamExecutor{core: c, models: models, tools: registry, scheduler: scheduler}
	c.configState.Store(&runtimeSnapshot{
		models:                models,
		team:                  team,
		attachmentLimits:      attachmentLimits,
		taskDefaults:          taskSettings{ContextWindow: projectConfig.Runtime.ContextWindow, ReserveOutputTokens: projectConfig.Runtime.ReserveOutputTokens, AutoCompact: projectConfig.Runtime.AutoCompact, AutoCompactThreshold: projectConfig.Runtime.AutoCompactThreshold},
		executionDefaults:     executionDefaults,
		personalInstructions:  config.PersonalInstructions,
		mcpServers:            projectconfig.CloneMCPServers(mcpServers),
		memoryDisabled:        config.Memory.Disabled,
		modelConfig:           config.ModelConfig,
		resolvedModelConfig:   resolvedModelConfig,
		modelProviders:        config.ModelProviders,
		protocolAdapters:      adapters,
		maxParallelAgents:     config.MaxParallelAgents,
		commandOutputMaxLines: projectConfig.Runtime.CommandOutputMaxLines,
		hostExecution:         config.Execution,
	})
	closeMCPManager := true
	defer func() {
		if closeMCPManager && c.mcpManager != nil {
			_ = c.mcpManager.Close(context.Background())
		}
	}()
	if factory != nil {
		mcpWorkspace := workspace
		if !hasWorkspace {
			mcpWorkspace = stateDir
			if mcpWorkspace == "" {
				mcpWorkspace = os.TempDir()
			}
		}
		mcpStateDir := stateDir
		if mcpStateDir != "" || len(mcpServers) > 0 {
			if mcpStateDir == "" {
				mcpStateDir = os.TempDir()
			}
			resolvedLimits := c.ProjectAttachmentLimits()
			mcpManager, err := factory(mcpapi.Options{
				Workspace: mcpWorkspace, StateDir: mcpStateDir, Servers: mcpServers,
				Limits:               mcpapi.Limits{MaxBinaryBlocks: resolvedLimits.MaxFiles, MaxFileBytes: resolvedLimits.MaxFileBytes, MaxTotalBytes: resolvedLimits.MaxTotalBytes},
				ReplaceToolOverrides: c.replaceMCPToolGroup,
				OnOverrideChange:     c.publishMCPOverride,
				Logger:               logger,
				RequestInteraction:   c.requestUserInteraction,
				RestoreEnabled:       config.RestoreEnabledMCP,
				Browser:              config.BrowserOpener,
				Credentials:          config.CredentialStorage,
			}, c.replaceToolGroup)
			if err != nil {
				return nil, err
			}
			if mcpManager == nil {
				return nil, errors.New("MCP factory returned no manager")
			}
			c.mcpManager = mcpManager
			if config.RestoreEnabledMCP {
				for _, restoreErr := range mcpManager.RestoreEnabled() {
					c.logger.Warn("could not restore enabled MCP server", "error_type", fmt.Sprintf("%T", restoreErr))
				}
			}
		}
	}
	c.runtime = agentruntime.NewResponder(checkpoints, callbackLimiter, c.logger)
	if err := c.registerGoalTools(); err != nil {
		return nil, err
	}
	registry.SetToolEventObserver(c.onToolEvent)
	registry.SetToolCallController(c.executeToolCall)
	registry.SetPermissionApprovalDecisionHandler(c.requestApprovalDecision)
	if permissionPolicy != nil {
		registry.SetPermissionPolicy(permissionPolicy)
	}
	if len(config.ToolInterceptors) > 0 {
		registry.SetToolInterceptors(config.ToolInterceptors)
	}
	if controlChannel != nil {
		ch, stop, subErr := controlChannel.SubscribeControl(context.Background())
		if subErr != nil {
			return nil, fmt.Errorf("subscribe control channel: %w", subErr)
		}
		c.stopControl = stop
		go c.consumeControlSignals(ch)
	}
	if len(config.Extensions) > 0 {
		if err := c.installExtensions(config.Extensions); err != nil {
			return nil, err
		}
	}
	closeCheckpoints, closeSessions, closeRegistry, closeMCPManager = false, false, false, false
	keepStateLock = true
	return c, nil
}

func (c *Core) consumeControlSignals(ch <-chan storage.ControlSignal) {
	if ch == nil {
		return
	}
	for sig := range ch {
		if sig.SessionID == "" {
			continue
		}
		switch sig.Kind {
		case storage.ControlInterrupt:
			if sig.ExecutionID != "" {
				// Broadcasts must never be forwarded by other subscribers.
				_, _ = c.interruptExecutionMode(context.Background(), sig.SessionID, sig.ExecutionID, false)
			}
		case storage.ControlWakeQueue:
			c.scheduleQueueDrain(sig.SessionID)
		}
	}
}

// currentConfig returns the active immutable runtime configuration snapshot.
func (c *Core) currentConfig() *runtimeSnapshot {
	if c == nil {
		return nil
	}
	return c.configState.Load()
}

func resolveMCPServers(servers map[string]projectconfig.MCPServerConfig, memoryDisabled bool) map[string]projectconfig.MCPServerConfig {
	if !memoryDisabled || len(servers) == 0 {
		return servers
	}
	if _, exists := servers["engram"]; !exists {
		return servers
	}
	cloned := make(map[string]projectconfig.MCPServerConfig, len(servers)-1)
	for name, server := range servers {
		if name != "engram" {
			cloned[name] = server
		}
	}
	return cloned
}

// MaxParallelAgents returns the maximum parallel agent limit for team delegations.
func (c *Core) MaxParallelAgents() int {
	snap := c.currentConfig()
	if snap == nil || snap.team == nil {
		return 0
	}
	return snap.team.MaxParallelAgents()
}

// ExecutionDefaults returns the resolved host and project execution limits.
// A running or paused task keeps its own effective limits in TaskState.Execution.
func (c *Core) ExecutionDefaults() ExecutionOptions {
	snap := c.currentConfig()
	if snap == nil {
		return ExecutionOptions{}
	}
	return snap.executionDefaults
}

func (c *Core) SetCommandToolchainPaths(paths []string) error {
	normalized, err := normalizeCommandToolchainPaths(paths)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.commandToolchainPaths = normalized
	c.mu.Unlock()
	if c.registry != nil {
		c.registry.SetCommandToolchainPaths(normalized)
	}
	return nil
}

func (c *Core) CommandToolchainPaths() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]string(nil), c.commandToolchainPaths...)
}

// CommandOutputMaxLines returns the configured optional maximum line count
// for command output (0 means unlimited lines, bounded by the 64 KB cap).
func (c *Core) CommandOutputMaxLines() int {
	snap := c.currentConfig()
	if snap == nil {
		return 0
	}
	return snap.commandOutputMaxLines
}

func (c *Core) PermissionProvider() profiles.Provider {
	if c == nil || c.registry == nil {
		return profiles.Default{}
	}
	return c.registry.PermissionProvider()
}
