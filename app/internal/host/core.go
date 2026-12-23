// Package core exposes the agent runtime without terminal presentation details.
//
// State changes are persisted before their effects run: tool invocations and
// approval decisions are stored first, and one invocation ID runs at most once
// across retry, recovery and crash takeover. Conversation history is
// append-only apart from compaction; declared tool definitions only grow and
// instruction text stays byte-stable within a session.
//
// Interactive approval offers allow-once, allow-session and deny. Only the
// user's explicit session choice persists with the session; new and forked
// sessions inherit neither approvals nor directory grants.
//
// Replaceable kernel providers register through provider slots. Config.Require
// lists the capabilities each slot must declare at startup, and startup fails
// when one is missing. Higher-level tool and feature composition lives in
// host/preset code. A requested sandbox restriction that the OS cannot enforce
// fails explicitly instead of falling back to direct execution.
package core

import (
	"context"
	"encoding/json"
	"errors"

	projectconfig "github.com/afterlune/lune/app/internal/host/internal/config"
	coreruntime "github.com/afterlune/lune/app/internal/host/internal/runtime"
	runtimetool "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	profiles "github.com/afterlune/lune/app/internal/host/permissions"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

// Core is the public handle for an embedded Lune microkernel runtime.
type Core struct {
	impl *coreruntime.Core
}

// New constructs a Core microkernel runtime with only the generic tool
// registry (select_tool_category) and caller-supplied Tools/Extensions.
// Callers supply model protocol adapters (for example via adapters/model)
// and domain toolsets (for example preset/coding or ext/coding/tools).
func New(config Config) (*Core, error) {
	var proj *projectconfig.ProjectConfig
	if config.ProjectConfig != nil {
		converted := toInternalProjectConfig(*config.ProjectConfig)
		proj = &converted
	}
	internalCfg := coreruntime.Config{
		Workspace:                 config.Workspace,
		WorkspaceIdentity:         config.WorkspaceIdentity,
		WorkspaceIdentityResolver: config.WorkspaceIdentityResolver,
		PrepareWorkspaceRebind:    config.PrepareWorkspaceRebind,
		WorkspaceCoordinator:      config.WorkspaceCoordinator,
		StateDir:                  config.StateDir,
		ExclusiveState:            config.ExclusiveState,
		Logger:                    config.Logger,
		ProjectConfig:             proj,
		ModelConfig:               config.ModelConfig,
		MaxParallelAgents:         config.MaxParallelAgents,
		ModelProviders:            config.ModelProviders,
		ProtocolAdapters:          config.ProtocolAdapters,
		Tools:                     config.Tools,
		CommandExecutor:           config.CommandExecutor,
		Execution:                 toInternalExecutionOptions(config.Execution),
		PersonalInstructions:      config.PersonalInstructions,
		MaxConcurrentCallbacks:    config.MaxConcurrentCallbacks,
		SessionStore:              config.SessionStore,
		LeaseGuard:                config.LeaseGuard,
		PermissionPolicy:          config.PermissionPolicy,
		PermissionProvider:        config.PermissionProvider,
		ToolInterceptors:          config.ToolInterceptors,
		ContextCompactor:          adaptCompactor(config.ContextCompactor),
		InstructionProvider:       adaptInstructionProvider(config.InstructionProvider),
		RuntimeContextBuilder:     adaptRuntimeContextBuilder(config.RuntimeContextBuilder),
		ModelRetryPolicy:          adaptModelRetryPolicy(config.ModelRetryPolicy),
		Tracer:                    config.Tracer,
		ExtensionConfigValidators: config.ExtensionConfigValidators,
		SessionSettingsResolver:   adaptSessionSettingsResolver(config.SessionSettingsResolver),
		ShutdownHooks:             config.ShutdownHooks,
		BeforeFinalizeHooks:       config.BeforeFinalizeHooks,
		TurnObservers:             config.TurnObservers,
		ContextContributors:       config.ContextContributors,
		Require:                   config.Require,
	}
	impl, err := coreruntime.NewWithRegistry(internalCfg, func(_ string, opts ...runtimetool.RegistryOptions) (*runtimetool.Registry, error) {
		if len(opts) > 0 {
			return runtimetool.NewRegistryWithOptions(opts[0])
		}
		return runtimetool.NewRegistry()
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return &Core{impl: impl}, nil
}

// DefaultProjectConfig returns default project settings for a host-owned
// configuration source.
func DefaultProjectConfig() ProjectConfig {
	return fromInternalProjectConfig(projectconfig.DefaultProjectConfig())
}

// ValidateModelConfig validates project model providers and profiles against
// the supplied protocol adapters.
func ValidateModelConfig(project ProjectConfig, adapters []publicmodel.ProtocolAdapter) error {
	return wrapError(coreruntime.ValidateModelConfig(toInternalProjectConfig(project), adapters))
}

// NewTaskInput creates a task input from any JSON-serializable value.
func NewTaskInput[T any](value T) (TaskInput, error) {
	in, err := coreruntime.NewTaskInput(value)
	return TaskInput{Raw: in.Raw}, wrapError(err)
}

// ParseTaskInput parses command-line text as JSON input or plain text.
func ParseTaskInput(line string) (TaskInput, error) {
	in, err := coreruntime.ParseTaskInput(line)
	return TaskInput{Raw: in.Raw}, wrapError(err)
}

// Lifecycle

func (c *Core) Close(ctx context.Context) error {
	if c == nil || c.impl == nil {
		return nil
	}
	return wrapError(c.impl.Close(ctx))
}

func (c *Core) BeginShutdown() error {
	if c == nil || c.impl == nil {
		return nil
	}
	return wrapError(c.impl.BeginShutdown())
}

func (c *Core) Shutdown(ctx context.Context) error {
	if c == nil || c.impl == nil {
		return nil
	}
	return wrapError(c.impl.Shutdown(ctx))
}

// Metadata & configuration

func (c *Core) Workspace() string {
	if c == nil || c.impl == nil {
		return ""
	}
	return c.impl.Workspace()
}

// StateDir returns the workspace state directory configured for this Core.
func (c *Core) StateDir() string {
	if c == nil || c.impl == nil {
		return ""
	}
	return c.impl.StateDir()
}

// WorkspaceIdentity returns the opaque host-provided identifier captured for
// this Core's workspace, or "" when none is configured.
func (c *Core) WorkspaceIdentity() string {
	if c == nil || c.impl == nil {
		return ""
	}
	return c.impl.WorkspaceIdentity()
}

func (c *Core) Diagnostics() []ExtensionDiagnostic {
	if c == nil || c.impl == nil {
		return nil
	}
	return c.impl.Diagnostics()
}

func (c *Core) MaxParallelAgents() int {
	if c == nil || c.impl == nil {
		return 0
	}
	return c.impl.MaxParallelAgents()
}

func (c *Core) ExtensionConfig(name string) (json.RawMessage, bool) {
	if c == nil || c.impl == nil {
		return nil, false
	}
	return c.impl.ExtensionConfig(name)
}

func (c *Core) ExecutionDefaults() ExecutionOptions {
	if c == nil || c.impl == nil {
		return ExecutionOptions{}
	}
	return fromInternalExecutionOptions(c.impl.ExecutionDefaults())
}

func (c *Core) ProjectContextDefaults() ContextDefaults {
	if c == nil || c.impl == nil {
		return ContextDefaults{}
	}
	return fromInternalContextDefaults(c.impl.ProjectContextDefaults())
}

func (c *Core) ProjectAttachmentLimits() AttachmentLimits {
	if c == nil || c.impl == nil {
		return AttachmentLimits{}
	}
	return fromInternalAttachmentLimits(c.impl.ProjectAttachmentLimits())
}

func (c *Core) PermissionProvider() profiles.Provider {
	if c == nil || c.impl == nil {
		return profiles.Default{}
	}
	return c.impl.PermissionProvider()
}

func (c *Core) PermissionMode() PermissionMode {
	if c == nil || c.impl == nil {
		return ""
	}
	return PermissionMode(c.impl.PermissionMode())
}

func (c *Core) SetPermissionMode(mode PermissionMode) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.SetPermissionMode(coreruntime.PermissionMode(mode)))
}

func (c *Core) ReloadProjectConfig(ctx context.Context, projectConfig ProjectConfig, personalInstructions string) (ConfigReloadResult, error) {
	if c == nil || c.impl == nil {
		return ConfigReloadResult{}, errors.New("core is nil")
	}
	res, err := c.impl.ReloadProjectConfig(ctx, toInternalProjectConfig(projectConfig), personalInstructions)
	return ConfigReloadResult{Reloaded: res.Reloaded}, wrapError(err)
}

func (c *Core) WithIdleRuntimeConfigLock(action string, fn func() error) error {
	if c == nil || c.impl == nil {
		return errors.New("core is unavailable")
	}
	return wrapError(c.impl.WithIdleRuntimeConfigLock(action, fn))
}

// Models

func (c *Core) ListModelProfiles() []ModelOption {
	if c == nil || c.impl == nil {
		return nil
	}
	return fromInternalModelOptions(c.impl.ListModelProfiles())
}

func (c *Core) ModelSupportsFastMode(profileID string) bool {
	if c == nil || c.impl == nil {
		return false
	}
	return c.impl.ModelSupportsFastMode(profileID)
}

func (c *Core) DefaultModelProfile() string {
	if c == nil || c.impl == nil {
		return ""
	}
	return c.impl.DefaultModelProfile()
}

func (c *Core) ModelForSession(ctx context.Context, sessionID string) string {
	if c == nil || c.impl == nil {
		return ""
	}
	return c.impl.ModelForSession(ctx, sessionID)
}

// Sessions

func (c *Core) CreateSession(ctx context.Context, history json.RawMessage) (Session, error) {
	if c == nil || c.impl == nil {
		return Session{}, errors.New("core is nil")
	}
	saved, err := c.impl.CreateSession(ctx, history)
	return fromInternalSession(saved), wrapError(err)
}

func (c *Core) CreateSessionWithSettings(ctx context.Context, history json.RawMessage, settings SessionSettings) (Session, error) {
	if c == nil || c.impl == nil {
		return Session{}, errors.New("core is nil")
	}
	saved, err := c.impl.CreateSessionWithSettings(ctx, history, toInternalSessionSettings(settings))
	return fromInternalSession(saved), wrapError(err)
}

func (c *Core) GetSession(ctx context.Context, id string) (Session, error) {
	if c == nil || c.impl == nil {
		return Session{}, errors.New("core is nil")
	}
	saved, err := c.impl.GetSession(ctx, id)
	return fromInternalSession(saved), wrapError(err)
}

func (c *Core) LatestSession(ctx context.Context) (Session, bool, error) {
	if c == nil || c.impl == nil {
		return Session{}, false, errors.New("core is nil")
	}
	saved, ok, err := c.impl.LatestSession(ctx)
	return fromInternalSession(saved), ok, wrapError(err)
}

func (c *Core) ListSessions(ctx context.Context, limit int, includeArchived bool) ([]Session, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	list, err := c.impl.ListSessions(ctx, limit, includeArchived)
	return fromInternalSessions(list), wrapError(err)
}

func (c *Core) ListSessionPage(ctx context.Context, offset, limit int, includeArchived bool) ([]Session, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	list, err := c.impl.ListSessionPage(ctx, offset, limit, includeArchived)
	return fromInternalSessions(list), wrapError(err)
}

func (c *Core) ListSessionIndex(ctx context.Context, includeArchived bool) ([]SessionIndexEntry, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	entries, err := c.impl.ListSessionIndex(ctx, includeArchived)
	if err != nil {
		return nil, wrapError(err)
	}
	if entries == nil {
		return nil, nil
	}
	out := make([]SessionIndexEntry, len(entries))
	for i, e := range entries {
		out[i] = SessionIndexEntry{
			ID:             e.ID,
			UpdatedAt:      e.UpdatedAt,
			Title:          e.Title,
			Archived:       e.Archived,
			RequiresRebind: e.RequiresRebind,
		}
	}
	return out, nil
}

func (c *Core) ListSessionTaskSnapshots(ctx context.Context) ([]SessionTaskSnapshot, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	list, err := c.impl.ListSessionTaskSnapshots(ctx)
	if err != nil {
		return nil, wrapError(err)
	}
	if list == nil {
		return nil, nil
	}
	out := make([]SessionTaskSnapshot, len(list))
	for i, s := range list {
		out[i] = SessionTaskSnapshot{
			SessionID:   s.SessionID,
			Status:      TaskStatus(s.Status),
			ExecutionID: s.ExecutionID,
			QueueCount:  s.QueueCount,
		}
	}
	return out, nil
}

func (c *Core) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.SetSessionTitle(ctx, sessionID, title))
}

func (c *Core) SetSessionArchived(ctx context.Context, sessionID string, archived bool) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.SetSessionArchived(ctx, sessionID, archived))
}

func (c *Core) SetSessionSettings(ctx context.Context, sessionID string, settings SessionSettings) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.SetSessionSettings(ctx, sessionID, toInternalSessionSettings(settings)))
}

func (c *Core) SetSessionPermissionMode(ctx context.Context, sessionID string, mode PermissionMode) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.SetSessionPermissionMode(ctx, sessionID, coreruntime.PermissionMode(mode)))
}

func (c *Core) DeleteSession(ctx context.Context, sessionID string) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.DeleteSession(ctx, sessionID))
}

// RebindSession binds an idle session to the current workspace directory
// identity while clearing persisted approvals, path grants, and provider context.
func (c *Core) RebindSession(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || c.impl == nil {
		return Session{}, errors.New("core is nil")
	}
	saved, err := c.impl.RebindSession(ctx, sessionID)
	return fromInternalSession(saved), wrapError(err)
}

func (c *Core) ForkSession(ctx context.Context, sessionID string) (Session, error) {
	if c == nil || c.impl == nil {
		return Session{}, errors.New("core is nil")
	}
	saved, err := c.impl.ForkSession(ctx, sessionID)
	return fromInternalSession(saved), wrapError(err)
}

func (c *Core) RewindSession(ctx context.Context, sessionID string, userTurns int) (int, error) {
	if c == nil || c.impl == nil {
		return 0, errors.New("core is nil")
	}
	removed, err := c.impl.RewindSession(ctx, sessionID, userTurns)
	return removed, wrapError(err)
}

func (c *Core) RewindSessionIfCurrent(ctx context.Context, sessionID string, userTurns int, digest string) (int, error) {
	if c == nil || c.impl == nil {
		return 0, errors.New("core is nil")
	}
	removed, err := c.impl.RewindSessionIfCurrent(ctx, sessionID, userTurns, digest)
	return removed, wrapError(err)
}

func (c *Core) EstimateSessionContext(saved Session, profileID string) (int64, error) {
	if c == nil || c.impl == nil {
		return 0, errors.New("core is nil")
	}
	est, err := c.impl.EstimateSessionContext(toInternalSession(saved), profileID)
	return est, wrapError(err)
}

// Execution & runtime handles

func (c *Core) OpenSessionRuntime(ctx context.Context, sessionID string) (*SessionRuntime, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	rt, err := c.impl.OpenSessionRuntime(ctx, sessionID)
	if err != nil {
		return nil, wrapError(err)
	}
	return &SessionRuntime{impl: rt}, nil
}

func (c *Core) OpenSessionRuntimeReadOnly(ctx context.Context, sessionID string) (*SessionRuntime, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	rt, err := c.impl.OpenSessionRuntimeReadOnly(ctx, sessionID)
	if err != nil {
		return nil, wrapError(err)
	}
	return &SessionRuntime{impl: rt}, nil
}

func (c *Core) RunTask(ctx context.Context, request TaskRequest) (TaskResult, error) {
	if c == nil || c.impl == nil {
		return TaskResult{}, errors.New("core is nil")
	}
	res, err := c.impl.RunTask(ctx, coreruntime.TaskRequest{
		SessionID:       request.SessionID,
		Input:           coreruntime.TaskInput{Raw: request.Input.Raw},
		Model:           request.Model,
		MaxToolRounds:   request.MaxToolRounds,
		Execution:       toInternalExecutionOptions(request.Execution),
		Extensions:      cloneRawMap(request.Extensions),
		PermissionLimit: coreruntime.PermissionMode(request.PermissionLimit), NoInteractiveDecisions: request.NoInteractiveDecisions,
		ResponseText: request.ResponseText,
	})
	return fromInternalTaskResult(res), wrapError(err)
}

// RunChildTask runs one non-interactive task for a delegating tool invocation.
// Descendants share the root execution's token budget and usage ledger.
func (c *Core) RunChildTask(ctx context.Context, history json.RawMessage, settings SessionSettings, input TaskInput, maxChildren, maxDepth int) (TaskResult, error) {
	if c == nil || c.impl == nil {
		return TaskResult{}, errors.New("core is nil")
	}
	res, err := c.impl.RunChildTask(ctx, history, toInternalSessionSettings(settings), coreruntime.TaskInput{Raw: input.Raw}, maxChildren, maxDepth)
	return fromInternalTaskResult(res), err
}

func (c *Core) ResumeTask(ctx context.Context, sessionID string, options ...ExecutionOptions) (TaskResult, error) {
	if c == nil || c.impl == nil {
		return TaskResult{}, errors.New("core is nil")
	}
	res, err := c.impl.ResumeTask(ctx, sessionID, toInternalExecutionOptionsSlice(options)...)
	return fromInternalTaskResult(res), wrapError(err)
}

func (c *Core) SubmitTurn(ctx context.Context, sessionID string, request TurnRequest, mode SubmissionMode) (TurnSubmission, error) {
	if c == nil || c.impl == nil {
		return TurnSubmission{}, errors.New("core is nil")
	}
	sub, err := c.impl.SubmitTurn(ctx, sessionID, toInternalTurnRequest(request), coreruntime.SubmissionMode(mode))
	return fromInternalTurnSubmission(sub), wrapError(err)
}

func (c *Core) Compact(ctx context.Context, sessionID string) (CompactionResult, error) {
	if c == nil || c.impl == nil {
		return CompactionResult{}, errors.New("core is nil")
	}
	res, err := c.impl.Compact(ctx, sessionID)
	return fromInternalCompactionResult(res), wrapError(err)
}

func (c *Core) State() TaskState {
	if c == nil || c.impl == nil {
		return TaskState{Status: TaskFailed}
	}
	return fromInternalTaskState(c.impl.State())
}

func (c *Core) ActiveTasks() []TaskState {
	if c == nil || c.impl == nil {
		return nil
	}
	list := c.impl.ActiveTasks()
	if list == nil {
		return nil
	}
	out := make([]TaskState, len(list))
	for i, s := range list {
		out[i] = fromInternalTaskState(s)
	}
	return out
}

func (c *Core) IsSessionRunning(sessionID string) bool {
	if c == nil || c.impl == nil {
		return false
	}
	return c.impl.IsSessionRunning(sessionID)
}

// Durable inspection & extensions

func (c *Core) DocumentStore() storage.DocumentStore {
	if c == nil || c.impl == nil {
		return nil
	}
	return c.impl.DocumentStore()
}

func (c *Core) NotifySessionEvents(sessionID string) {
	if c == nil || c.impl == nil {
		return
	}
	c.impl.NotifySessionEvents(sessionID)
}

func (c *Core) EmitExtensionEvent(ctx context.Context, sessionID, extension, eventType string, payload json.RawMessage) error {
	if c == nil || c.impl == nil {
		return errors.New("core is unavailable")
	}
	return wrapError(c.impl.EmitExtensionEvent(ctx, sessionID, extension, eventType, payload))
}

func (c *Core) TurnResult(ctx context.Context, sessionID, executionID string) (storage.TurnResult, bool, error) {
	if c == nil || c.impl == nil {
		return storage.TurnResult{}, false, errors.New("core is nil")
	}
	res, ok, err := c.impl.TurnResult(ctx, sessionID, executionID)
	return res, ok, wrapError(err)
}

func (c *Core) RuntimeEventsAfter(ctx context.Context, sessionID string, cursor int64, limit int) ([]storage.RuntimeEvent, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	events, err := c.impl.RuntimeEventsAfter(ctx, sessionID, cursor, limit)
	return events, wrapError(err)
}

func (c *Core) QueuedTurns(ctx context.Context, sessionID string) ([]storage.QueuedTurn, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	turns, err := c.impl.QueuedTurns(ctx, sessionID)
	return turns, wrapError(err)
}

// Tool groups

func (c *Core) ReplaceToolGroup(source string, registrations []publictool.Registration) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.ReplaceToolGroup(source, registrations))
}

func (c *Core) ReplaceToolGroupWithOverrides(source string, registrations []publictool.Registration) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.ReplaceToolGroupWithOverrides(source, registrations))
}

// External waits

func (c *Core) PendingExternalWaits(ctx context.Context, sessionID string) ([]ExternalWaitInfo, error) {
	if c == nil || c.impl == nil {
		return nil, errors.New("core is nil")
	}
	waits, err := c.impl.PendingExternalWaits(ctx, sessionID)
	return fromInternalExternalWaitInfos(waits), wrapError(err)
}

func (c *Core) CompleteExternalWait(ctx context.Context, sessionID, waitID string, result ExternalWaitResult) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.CompleteExternalWait(ctx, sessionID, waitID, toInternalExternalWaitResult(result)))
}

func (c *Core) CompleteExternalWaitWithPermissionLimit(ctx context.Context, sessionID, waitID string, result ExternalWaitResult, permissionLimit PermissionMode) error {
	if c == nil || c.impl == nil {
		return errors.New("core is nil")
	}
	return wrapError(c.impl.CompleteExternalWaitWithPermissionLimit(ctx, sessionID, waitID, toInternalExternalWaitResult(result), coreruntime.PermissionMode(permissionLimit)))
}

// ModelServiceIdentity returns the provider label and an opaque identity bound
// to its registered name, protocol and endpoint. Credentials are excluded.
func (c *Core) ModelServiceIdentity(profile string) (string, string, error) {
	return c.impl.ModelServiceIdentity(profile)
}
