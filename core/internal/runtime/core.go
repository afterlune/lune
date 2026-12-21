// Package runtime implements the embedded agent runtime exposed by Core.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	profiles "github.com/afterlune/lune/core/permissions"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/agentgraph"
	"github.com/afterlune/lune/core/internal/agentruntime"
	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/model"
	"github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/model/cachewire"
	"github.com/afterlune/lune/core/observe"
	"github.com/afterlune/lune/core/storage"
	storageMemory "github.com/afterlune/lune/core/storage/memory"
	publictool "github.com/afterlune/lune/core/tool"
	graph "github.com/afterlune/luneGraph"
)

// Config constructs an embedded runtime. ProjectConfig, when supplied, is the
// complete project configuration and prevents config.json from being read.
// Without it, project settings are loaded from config.json. ModelConfig and
// MaxParallelAgents overlay the matching catalog and runtime values.
type Config struct {
	Workspace                 string
	WorkspaceIdentity         string
	WorkspaceIdentityResolver func() (string, error)
	PrepareWorkspaceRebind    func(context.Context) (storage.WorkspaceRebind, error)
	WorkspaceCoordinator      storage.WorkspaceCoordinator
	StateDir                  string
	// ExclusiveState reserves StateDir for an independently managed Core process.
	ExclusiveState bool
	// Logger receives structured logs from this Core and its internal components.
	// When nil, New captures slog.Default() for the Core's lifetime.
	Logger            *slog.Logger
	ProjectConfig     *projectconfig.ProjectConfig
	ModelConfig       *publicmodel.Config
	MaxParallelAgents int
	ModelProviders    map[string]publicmodel.Provider
	ProtocolAdapters  []publicmodel.ProtocolAdapter
	Tools             []publictool.Registration
	CommandExecutor   publictool.CommandExecutor
	// SandboxHelperPath optionally selects the lune-sandbox companion binary.
	// When empty, Core searches beside the host executable and then PATH.
	SandboxHelperPath string
	// Deprecated: local commands now always run through the kernel sandbox.
	AllowLocalCommand bool
	Execution         ExecutionOptions
	// PersonalInstructions supplies user-level guidance shared by this Core's sessions.
	// New tasks snapshot the text for recovery; changes require creating a new Core.
	PersonalInstructions string
	// MaxConcurrentCallbacks caps callback work across all sessions in this Core.
	MaxConcurrentCallbacks int

	// SessionStore overrides the durable session, queue, tool-invocation, and
	// runtime-event store. When nil, Core defaults to an ephemeral per-instance
	// in-memory store (core/storage/memory) that does not persist across restarts;
	// callers requiring durability must inject a persistent store such as
	// adapters/storage/sqlite or adapters/storage/postgres.
	SessionStore storage.SessionStore
	// GraphStore overrides the checkpoint backend. When nil, Core defaults to an
	// ephemeral per-instance in-memory store (core/storage/memory) that does not
	// persist across restarts; callers requiring durability must inject a
	// persistent store such as adapters/storage/sqlite or adapters/storage/postgres.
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
	// ExtensionConfigValidators validates opaque ProjectConfig.Extensions sections.
	// Any non-null section present at startup or reload without a matching
	// validator fails explicitly so unconfigured extensions never silently no-op.
	ExtensionConfigValidators map[string]func(json.RawMessage) error
	// SessionSettingsResolver lets an orchestration extension validate opaque
	// SessionSettings.Extensions entries and resolve turn-level overrides.
	SessionSettingsResolver SessionSettingsResolver
	// ShutdownHooks are named cleanup callbacks invoked in LIFO order when Core closes.
	ShutdownHooks []ext.ShutdownHook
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

type runtimeSnapshot struct {
	models               *model.ProviderCatalog
	attachmentLimits     projectconfig.AttachmentLimits
	runtimeConfig        projectconfig.RuntimeConfig
	extensionConfigs     map[string]json.RawMessage
	extensionValidators  map[string]func(json.RawMessage) error
	taskDefaults         taskSettings
	executionDefaults    ExecutionOptions
	personalInstructions string
	modelConfig          *publicmodel.Config
	resolvedModelConfig  model.Config
	modelProviders       map[string]publicmodel.Provider
	protocolAdapters     []publicmodel.ProtocolAdapter
	maxParallelAgents    int
	hostExecution        ExecutionOptions
}

type Core struct {
	logger                    *slog.Logger
	cacheWire                 cachewire.History
	workspace                 string
	workspaceIdentity         atomic.Pointer[string]
	workspaceIdentityResolver func() (string, error)
	prepareWorkspaceRebind    func(context.Context) (storage.WorkspaceRebind, error)
	workspaceCoordinator      storage.WorkspaceCoordinator
	workspaceLess             bool
	stateDir                  string
	registry                  *tool.Registry
	runtime                   *agentruntime.Responder
	configState               atomic.Pointer[runtimeSnapshot]
	checkpoints               graphCheckpointStore
	sessions                  storage.SessionStore
	ownCheckpoints            bool
	ownSessions               bool
	eventBroker               storage.EventBroker
	leaseGuard                storage.LeaseGuard
	controlChannel            storage.ControlChannel
	stopControl               func()
	compactor                 ContextCompactor
	instructionProvider       InstructionProvider
	contextBuilder            RuntimeContextBuilder
	retryPolicy               ModelRetryPolicy
	settingsResolver          SessionSettingsResolver
	tracer                    observe.Tracer
	beforeFinalizeHooks       []ext.BeforeFinalizeHook
	turnObservers             []ext.TurnObserver
	contextContributors       []ext.ContextContributor
	graphExtensions           []ext.GraphExtension
	shutdownHooks             []ext.ShutdownHook
	extensions                *extensionSet
	// configMu serializes ReloadConfig and initial snapshot transitions.
	configMu        sync.Mutex
	callbackLimiter *graph.Limiter
	// liveExecutions keeps warm Graph handles for Advance; checkpoints remain
	// the recovery source after process restart.
	liveExecutions map[string]*graph.Execution[agentgraph.State]
	sessionLocks   map[string]*sessionLockEntry

	mu                 sync.RWMutex
	eventHubMu         sync.Mutex
	runtimeConfigMu    sync.RWMutex
	active             TaskState
	activeTasks        map[string]TaskState
	taskCancels        map[string]context.CancelFunc
	approvals          map[string]pendingApproval
	eventHubs          map[string]*sessionEventHub
	queueDraining      map[string]bool
	steeringExecutions map[string]string
	queueMutationMu    sync.Mutex
	turnWaiters        map[string]chan turnResult
	executionRuns      map[string]chan struct{}
	interruptRequests  map[string]bool
	// finishingExecutions records whether cancellation was accepted before finishing.
	finishingExecutions map[string]bool
	queueDrainWG        sync.WaitGroup
	sessionOps          sync.WaitGroup
	closed              bool
	closing             bool
	preserveOnClose     bool
	shutdownDrainErr    error
	closeAttempt        chan struct{}
	closeDone           chan struct{}
	closeErr            error
}

// RegistryFactory creates a workspace registry with the supplied tools.
type RegistryFactory func(string, ...tool.RegistryOptions) (*tool.Registry, error)

func NewWithRegistry(config Config, registryFactory RegistryFactory) (_ *Core, err error) {
	config.ProtocolAdapters = slices.Clone(config.ProtocolAdapters)
	config.ModelProviders = maps.Clone(config.ModelProviders)
	logger := config.Logger
	if logger == nil {
		logger = slog.Default()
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
	workspace := strings.TrimSpace(config.Workspace)
	hasWorkspace := workspace != ""
	workspaceIdentity := strings.TrimSpace(config.WorkspaceIdentity)
	if config.WorkspaceIdentityResolver != nil {
		resolved, idErr := config.WorkspaceIdentityResolver()
		if idErr != nil {
			return nil, fmt.Errorf("resolve workspace identity: %w", idErr)
		}
		resolved = strings.TrimSpace(resolved)
		if resolved == "" {
			return nil, errors.New("workspace identity resolver returned an empty identity")
		}
		workspaceIdentity = resolved
	}
	stateDir := config.StateDir
	if stateDir == "" && !hasWorkspace && (config.SessionStore == nil || config.GraphStore == nil || config.LeaseGuard == nil) {
		return nil, errors.New("StateDir is required when running without a workspace unless custom SessionStore, GraphStore, and LeaseGuard are provided")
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
	if hasExecutor {
		config.CommandExecutor = executor
	}
	leaseGuard, _ := extensions.lease.Get()
	configWorkspace := workspace
	if !hasWorkspace {
		configWorkspace = ""
	}
	extensionValidators := maps.Clone(config.ExtensionConfigValidators)
	projectConfig, err := projectconfig.LoadRegistered(configWorkspace, config.ModelConfig, config.ModelProviders, config.ProjectConfig, config.MaxParallelAgents, extensionValidators)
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
		Tools: hostTools, Logger: logger,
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
		memCheckpoints := newJSONGraphStore(storageMemory.NewGraphStore())
		if err := provide(extensions.graph, "default", memCheckpoints, "memory"); err != nil {
			_ = memCheckpoints.Close()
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
		var memSessions storage.SessionStore = storageMemory.NewSessionStore()
		if err := provide(extensions.sessions, "default", memSessions, "memory"); err != nil {
			_ = memSessions.Close()
			return nil, err
		}
		sessions, _ = extensions.sessions.Get()
		ownSessions = true
	}
	workspaceCoordinator := config.WorkspaceCoordinator
	if workspaceCoordinator == nil {
		workspaceCoordinator, _ = sessions.(storage.WorkspaceCoordinator)
	}
	if hasWorkspace && workspaceCoordinator == nil {
		if reporter, ok := sessions.(interface{ Capabilities() []string }); ok && slices.Contains(reporter.Capabilities(), "shared") {
			return nil, errors.New("workspace coordinator is required for a shared session store")
		}
	}
	closeSessions := ownSessions
	defer func() {
		if closeSessions && sessions != nil {
			_ = sessions.Close()
		}
	}()
	executionDefaults := config.Execution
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
	compactor, _ := extensions.compactor.Get()
	instructionProvider, _ := extensions.instructions.Get()
	contextBuilder, _ := extensions.context.Get()
	retryPolicy, _ := extensions.retry.Get()
	tracer, _ := extensions.tracer.Get()
	if tracer == nil {
		tracer = observe.NoopTracer{}
	}

	shutdownHooks := make([]ext.ShutdownHook, 0, len(config.ShutdownHooks))
	for _, hook := range config.ShutdownHooks {
		if hook.Close != nil {
			shutdownHooks = append(shutdownHooks, hook)
		}
	}

	c := &Core{
		logger:                    logger,
		workspace:                 storageWorkspace,
		workspaceIdentityResolver: config.WorkspaceIdentityResolver,
		prepareWorkspaceRebind:    config.PrepareWorkspaceRebind,
		workspaceCoordinator:      workspaceCoordinator,
		workspaceLess:             !hasWorkspace,
		stateDir:                  stateDir,
		registry:                  registry,
		checkpoints:               checkpoints,
		sessions:                  sessions,
		ownCheckpoints:            ownCheckpoints,
		ownSessions:               ownSessions,
		eventBroker:               eventBroker,
		leaseGuard:                leaseGuard,
		controlChannel:            controlChannel,
		compactor:                 compactor,
		instructionProvider:       instructionProvider,
		contextBuilder:            contextBuilder,
		retryPolicy:               retryPolicy,
		settingsResolver:          config.SessionSettingsResolver,
		tracer:                    tracer,
		beforeFinalizeHooks:       slices.Clone(config.BeforeFinalizeHooks),
		turnObservers:             slices.Clone(config.TurnObservers),
		contextContributors:       slices.Clone(config.ContextContributors),
		graphExtensions:           slices.Clone(config.GraphExtensions),
		shutdownHooks:             shutdownHooks,
		extensions:                extensions,
		callbackLimiter:           callbackLimiter,
		liveExecutions:            make(map[string]*graph.Execution[agentgraph.State]),
		active:                    TaskState{Status: TaskIdle},
		activeTasks:               make(map[string]TaskState),
		taskCancels:               make(map[string]context.CancelFunc),
		approvals:                 make(map[string]pendingApproval),
		eventHubs:                 make(map[string]*sessionEventHub),
		queueDraining:             make(map[string]bool),
		steeringExecutions:        make(map[string]string),
		turnWaiters:               make(map[string]chan turnResult),
		executionRuns:             make(map[string]chan struct{}),
		interruptRequests:         make(map[string]bool),
		sessionLocks:              make(map[string]*sessionLockEntry),
	}
	c.storeWorkspaceIdentity(workspaceIdentity)
	attachmentLimits := projectConfig.Attachments
	c.configState.Store(&runtimeSnapshot{
		models:               models,
		attachmentLimits:     attachmentLimits,
		runtimeConfig:        projectConfig.Runtime,
		extensionConfigs:     projectconfig.CloneExtensions(projectConfig.Extensions),
		extensionValidators:  extensionValidators,
		taskDefaults:         taskSettings{ContextWindow: projectConfig.Runtime.ContextWindow, ReserveOutputTokens: projectConfig.Runtime.ReserveOutputTokens, AutoCompact: projectConfig.Runtime.AutoCompact, AutoCompactThreshold: projectConfig.Runtime.AutoCompactThreshold},
		executionDefaults:    executionDefaults,
		personalInstructions: config.PersonalInstructions,
		modelConfig:          config.ModelConfig,
		resolvedModelConfig:  resolvedModelConfig,
		modelProviders:       config.ModelProviders,
		protocolAdapters:     adapters,
		maxParallelAgents:    config.MaxParallelAgents,
		hostExecution:        config.Execution,
	})
	c.runtime = agentruntime.NewResponder(checkpoints, callbackLimiter, c.logger)
	registry.SetWorkspaceIdentity(workspaceIdentity)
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
	closeCheckpoints, closeSessions, closeRegistry = false, false, false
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

// ValidateModelConfig validates project model providers and profiles against
// the supplied protocol adapters.
func ValidateModelConfig(project projectconfig.ProjectConfig, adapters []publicmodel.ProtocolAdapter) error {
	cfg := projectconfig.Config{ProjectConfig: project}
	_, err := model.NewProviderCatalogWithHostProviders(cfg.ModelConfig(), nil, adapters)
	return err
}

// currentConfig returns the active immutable runtime configuration snapshot.
func (c *Core) currentConfig() *runtimeSnapshot {
	if c == nil {
		return nil
	}
	return c.configState.Load()
}

// MaxParallelAgents returns the configured parallel agent limit.
func (c *Core) MaxParallelAgents() int {
	snap := c.currentConfig()
	if snap == nil || snap.models == nil {
		return 0
	}
	return snap.models.ParallelLimit()
}

// ProjectRuntimeConfig returns the active project runtime configuration snapshot.
func (c *Core) ProjectRuntimeConfig() projectconfig.RuntimeConfig {
	snap := c.currentConfig()
	if snap == nil {
		return projectconfig.RuntimeConfig{}
	}
	return snap.runtimeConfig
}

// ExtensionConfig returns a copy of the active opaque JSON configuration
// section owned by name, if present.
func (c *Core) ExtensionConfig(name string) (json.RawMessage, bool) {
	snap := c.currentConfig()
	if snap == nil || len(snap.extensionConfigs) == 0 {
		return nil, false
	}
	raw, ok := snap.extensionConfigs[name]
	if !ok {
		return nil, false
	}
	if raw == nil {
		return nil, true
	}
	copied := make(json.RawMessage, len(raw))
	copy(copied, raw)
	return copied, true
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

func (c *Core) PermissionProvider() profiles.Provider {
	if c == nil || c.registry == nil {
		return profiles.Default{}
	}
	return c.registry.PermissionProvider()
}

// DocumentStore returns the active generic extension DocumentStore owned by this Core.
func (c *Core) DocumentStore() storage.DocumentStore {
	if c == nil {
		return nil
	}
	return c.sessions
}

// NotifySessionEvents wakes live event subscribers after an extension commits
// a durable event (for example through DocumentStore.MutateDocument).
func (c *Core) NotifySessionEvents(sessionID string) {
	if c == nil || sessionID == "" {
		return
	}
	c.notifyEventHub(sessionID)
}

// TurnResult loads a persisted turn result for sessionID and executionID without waiting.
func (c *Core) TurnResult(ctx context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	if c == nil || ctx == nil || sessionID == "" || executionID == "" {
		return storage.TurnResult{}, false, errors.New("core, context, session id, and execution id are required")
	}
	return c.sessions.TurnResult(ctx, sessionID, executionID)
}

// RuntimeEventsAfter reads durable runtime events after cursor for sessionID.
func (c *Core) RuntimeEventsAfter(ctx context.Context, sessionID string, cursor int64, limit int) ([]storage.RuntimeEvent, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("core, context, and session id are required")
	}
	return c.sessions.RuntimeEventsAfter(ctx, sessionID, cursor, limit)
}

// QueuedTurns lists queued turns for sessionID.
func (c *Core) QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error) {
	if c == nil || ctx == nil || sessionID == "" {
		return nil, errors.New("core, context, and session id are required")
	}
	return c.sessions.QueuedTurns(ctx, sessionID)
}

// IsSessionRunning reports whether sessionID currently has an active running execution.
func (c *Core) IsSessionRunning(sessionID string) bool {
	if c == nil || sessionID == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionIsRunningLocked(sessionID)
}

// CreateSessionWithSettings creates a new session initialized with settings.
func (c *Core) CreateSessionWithSettings(ctx context.Context, metadata json.RawMessage, settings SessionSettings) (Session, error) {
	return c.createSession(ctx, metadata, settings)
}

// SubmitTurn submits a turn to sessionID using the optional queue admission lock.
func (c *Core) SubmitTurn(ctx context.Context, sessionID string, request TurnRequest, mode SubmissionMode) (TurnSubmission, error) {
	sub, _, err := c.submitTurn(ctx, sessionID, request, mode, false)
	return sub, err
}
