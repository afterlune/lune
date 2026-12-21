package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/afterlune/lune/core/ext"
	coreruntime "github.com/afterlune/lune/core/internal/runtime"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/observe"
	profiles "github.com/afterlune/lune/core/permissions"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	CommandRunning     = publictool.CommandRunning
	CommandStopping    = publictool.CommandStopping
	CommandSucceeded   = publictool.CommandSucceeded
	CommandFailed      = publictool.CommandFailed
	CommandCancelled   = publictool.CommandCancelled
	CommandTimedOut    = publictool.CommandTimedOut
	CommandInterrupted = publictool.CommandInterrupted
)

// BudgetReason identifies the execution limit that paused a task.
type BudgetReason string

const (
	BudgetMaxSteps       BudgetReason = "max_steps"
	BudgetMaxInvocations BudgetReason = "max_invocations"
	BudgetMaxTokens      BudgetReason = "max_tokens"
)

// UsagePurpose classifies a model request recorded in session usage history.
type UsagePurpose string

const (
	UsagePurposeMain       UsagePurpose = "main"
	UsagePurposeCompaction UsagePurpose = "compaction"
	UsagePurposeTeam       UsagePurpose = "team"
)

const (
	DefaultAutoCompactThreshold    = 0.8
	DefaultAttachmentMaxFiles      = 5
	DefaultAttachmentMaxFileBytes  = int64(10 << 20)
	DefaultAttachmentMaxTotalBytes = int64(20 << 20)
	CurrentSessionDataVersion      = 7
)

// EventKind identifies the kind of runtime event emitted on a session stream.
type EventKind string

const (
	EventTaskStarted           EventKind = "task_started"
	EventTaskFinished          EventKind = "task_finished"
	EventTaskDiscarded         EventKind = "task_discarded"
	EventTaskQueued            EventKind = "task_queued"
	EventTaskInputInjected     EventKind = "task_input_injected"
	EventRuntimeStreamFailed   EventKind = "runtime_stream_failed"
	EventRuntimeReplayComplete EventKind = "runtime_replay_complete"
	EventCommandStarted        EventKind = "command_started"
	EventCommandFinished       EventKind = "command_finished"
	EventToolStarted           EventKind = "tool_started"
	EventToolFinished          EventKind = "tool_finished"
	EventToolDetails           EventKind = "tool_details"
	EventUsage                 EventKind = "usage"
	EventApprovalRequired      EventKind = "approval_required"
	EventApprovalCancelled     EventKind = "approval_cancelled"
	EventAgentStarted          EventKind = "agent_started"
	EventAgentFinished         EventKind = "agent_finished"
	EventModelRetry            EventKind = "model_retry"
	EventModelRecoveryRequired EventKind = "model_recovery_required"
	EventModelRecoveryResumed  EventKind = "model_recovery_resumed"
	EventModelStream           EventKind = "model_stream"
	EventContextCompaction     EventKind = "context_compaction"
	EventToolRecoveryRequired  EventKind = "tool_recovery_required"
	EventConfigReloaded        EventKind = "config_reloaded"
	EventExternalWaitRequired  EventKind = "external_wait_required"
	EventExtension             EventKind = "extension"
)

// PendingRequestKind identifies the kind of durable pending request in a session.
type PendingRequestKind string

const (
	PendingModelRecoveryRequest PendingRequestKind = "model_recovery"
	PendingApproval             PendingRequestKind = "approval"
	PendingToolRecovery         PendingRequestKind = "tool_recovery"
	PendingExternalWaitRequest  PendingRequestKind = "external_wait"
)

// PermissionMode names a permission profile mode enforced by Core.
type PermissionMode string

const (
	PermissionReadOnly   PermissionMode = "read-only"
	PermissionWorkspace  PermissionMode = "workspace"
	PermissionFullAccess PermissionMode = "full-access"
)

// SubmissionMode controls how a turn is admitted to a session's queue.
type SubmissionMode string

const (
	StartIfIdle SubmissionMode = "start_if_idle"
	QueueInput  SubmissionMode = "queue_input"
	SteerInput  SubmissionMode = "steer_input"
)

// SubmissionStatus describes whether a submitted turn started immediately or queued.
type SubmissionStatus string

const (
	SubmissionAccepted SubmissionStatus = "accepted"
	SubmissionQueued   SubmissionStatus = "queued"
)

// TaskStatus reports the lifecycle state of a task.
type TaskStatus string

const (
	TaskIdle      TaskStatus = "idle"
	TaskQueued    TaskStatus = "queued"
	TaskRunning   TaskStatus = "running"
	TaskPaused    TaskStatus = "paused"
	TaskCompleted TaskStatus = "completed"
	TaskFailed    TaskStatus = "failed"
	TaskCancelled TaskStatus = "cancelled"
	TaskDiscarded TaskStatus = "discarded"
)

// ToolRecoveryDecision chooses how to resolve an unknown-outcome tool invocation.
type ToolRecoveryDecision string

const (
	ToolRecoveryRetry ToolRecoveryDecision = "retry"
	ToolRecoverySkip  ToolRecoveryDecision = "skip"
)

var (
	ErrSessionBusy                 = coreruntime.ErrSessionBusy
	ErrSessionNotFound             = coreruntime.ErrSessionNotFound
	ErrTaskPaused                  = coreruntime.ErrTaskPaused
	ErrTurnNotFound                = coreruntime.ErrTurnNotFound
	ErrQueuedTurnStarted           = coreruntime.ErrQueuedTurnStarted
	ErrModelRetryNotReady          = coreruntime.ErrModelRetryNotReady
	ErrSessionInUse                = coreruntime.ErrSessionInUse
	ErrToolInvocationPersistence   = coreruntime.ErrToolInvocationPersistence
	ErrToolRecoveryRetryNotAllowed = coreruntime.ErrToolRecoveryRetryNotAllowed
	ErrLeaseLost                   = storage.ErrLeaseLost
	ErrGraphUpgradeRequired        = storage.ErrGraphUpgradeRequired
	ErrWorkspaceIdentityMismatch   = coreruntime.ErrWorkspaceIdentityMismatch
	ErrWorkspaceBusy               = storage.ErrWorkspaceBusy
)

// Public subpackage re-exports (all stable public contracts).
type CommandInfo = publictool.CommandInfo
type CommandOptions = publictool.CommandOptions
type CommandOutput = publictool.CommandOutput
type CommandReadOptions = publictool.CommandReadOptions
type CommandStatus = publictool.CommandStatus
type Capability = ext.Capability
type ExtensionDiagnostic = ext.Entry
type ModelFailure = publicmodel.Failure
type PermissionProvider = profiles.Provider
type PermissionProfile = profiles.Mode
type ResponseText = publicmodel.ResponseText
type ResponseTextFormat = publicmodel.ResponseTextFormat
type SessionApproval = publictool.SessionApproval
type SessionStore = storage.SessionStore
type GraphStore = storage.GraphStore
type EventBroker = storage.EventBroker
type EventSubscription = storage.EventSubscription
type LeaseGuard = storage.LeaseGuard
type Lease = storage.Lease
type ControlChannel = storage.ControlChannel
type ControlSignal = storage.ControlSignal
type ControlSignalKind = storage.ControlSignalKind
type PermissionDecisionKind = publictool.PermissionDecisionKind
type PermissionEvaluation = publictool.PermissionEvaluation
type PermissionVerdict = publictool.PermissionVerdict
type PermissionPolicy = publictool.PermissionPolicy
type ToolVisibilityPolicy = publictool.ToolVisibilityPolicy
type ToolInvocation = publictool.ToolInvocation
type ToolInvoker = publictool.ToolInvoker
type ToolInterceptor = publictool.Interceptor
type SuspendError = publictool.SuspendError

const (
	TextFormatText       = publicmodel.TextFormatText
	TextFormatJSONObject = publicmodel.TextFormatJSONObject
	TextFormatJSONSchema = publicmodel.TextFormatJSONSchema
)

const (
	ControlInterrupt = storage.ControlInterrupt
	ControlWakeQueue = storage.ControlWakeQueue
)

const (
	PermissionAllow           = publictool.PermissionAllow
	PermissionDeny            = publictool.PermissionDeny
	PermissionRequireApproval = publictool.PermissionRequireApproval
)

// TurnSettingsIntent describes the turn context supplied to a
// SessionSettingsResolver when resolving per-turn model and budget overrides.
type TurnSettingsIntent struct {
	PlanMode      bool
	ModelOverride string
}

// SessionSettingsResolver lets an orchestration extension validate opaque
// SessionSettings.Extensions entries and resolve turn-level model and budget
// overrides without embedding role topology types in core.
type SessionSettingsResolver interface {
	ValidateSessionSettings(settings SessionSettings, defaults ContextDefaults, profiles map[string]ModelOption) error
	ResolveTurnSettings(settings SessionSettings, intent TurnSettingsIntent, defaults ContextDefaults, profiles map[string]ModelOption) (resolved SessionSettings, enforceContextBudget bool, err error)
}

type (
	WorkspaceUse         = storage.WorkspaceUse
	WorkspaceCoordinator = storage.WorkspaceCoordinator
	WorkspaceRebind      = storage.WorkspaceRebind
)

// Config constructs an embedded Core runtime.
type Config struct {
	// Workspace is an opaque host scope. Filesystem semantics belong to the host or coding extension.
	Workspace string
	// WorkspaceIdentity binds sessions and approvals to one active host workspace object.
	WorkspaceIdentity string
	// WorkspaceIdentityResolver observes the live host identity so unexpected object replacement fails closed.
	WorkspaceIdentityResolver func() (string, error)
	// PrepareWorkspaceRebind validates and opens replacement resources without changing active state.
	PrepareWorkspaceRebind func(context.Context) (WorkspaceRebind, error)
	// WorkspaceCoordinator excludes task execution while workspace rebind is committing across instances.
	WorkspaceCoordinator      WorkspaceCoordinator
	StateDir                  string
	ExclusiveState            bool
	Logger                    *slog.Logger
	ProjectConfig             *ProjectConfig
	ModelConfig               *publicmodel.Config
	MaxParallelAgents         int
	ModelProviders            map[string]publicmodel.Provider
	ProtocolAdapters          []publicmodel.ProtocolAdapter
	Tools                     []publictool.Registration
	CommandExecutor           publictool.CommandExecutor
	SandboxHelperPath         string
	AllowLocalCommand         bool
	Execution                 ExecutionOptions
	PersonalInstructions      string
	MaxConcurrentCallbacks    int
	SessionStore              storage.SessionStore
	GraphStore                storage.GraphStore
	EventBroker               storage.EventBroker
	LeaseGuard                storage.LeaseGuard
	ControlChannel            storage.ControlChannel
	PermissionPolicy          publictool.PermissionPolicy
	PermissionProvider        profiles.Provider
	ToolInterceptors          []publictool.Interceptor
	ContextCompactor          ContextCompactor
	InstructionProvider       InstructionProvider
	RuntimeContextBuilder     RuntimeContextBuilder
	ModelRetryPolicy          ModelRetryPolicy
	Tracer                    observe.Tracer
	ExtensionConfigValidators map[string]func(json.RawMessage) error
	SessionSettingsResolver   SessionSettingsResolver
	ShutdownHooks             []ext.ShutdownHook
	GraphExtensions           []ext.GraphExtension
	BeforeFinalizeHooks       []ext.BeforeFinalizeHook
	TurnObservers             []ext.TurnObserver
	ContextContributors       []ext.ContextContributor
	Require                   map[string][]Capability
}

// RuntimeConfig contains kernel task defaults and execution limits.
type RuntimeConfig struct {
	Permissions struct {
		Normal string `json:"normal,omitempty"`
		Plan   string `json:"plan,omitempty"`
	} `json:"permissions,omitzero"`
	MaxParallelAgents    int     `json:"maxParallelAgents,omitempty"`
	ContextWindow        int64   `json:"contextWindow,omitempty"`
	AutoCompact          bool    `json:"autoCompact"`
	AutoCompactThreshold float64 `json:"autoCompactThreshold,omitempty"`
	ReserveOutputTokens  int64   `json:"reserveOutputTokens,omitempty"`
}

// ProjectRuntimeConfig is an alias to RuntimeConfig within package core.
type ProjectRuntimeConfig = RuntimeConfig

// ProjectAttachmentLimits configures image attachments accepted by Core task input.
type ProjectAttachmentLimits struct {
	MaxFiles      int   `json:"maxFiles,omitempty"`
	MaxFileBytes  int64 `json:"maxFileBytes,omitempty"`
	MaxTotalBytes int64 `json:"maxTotalBytes,omitempty"`
}

// ImageMaxBytes returns the maximum byte limit for a single attachment image.
func (l ProjectAttachmentLimits) ImageMaxBytes() int64 {
	return toInternalAttachmentLimits(l).ImageMaxBytes()
}

// ProjectConfig is the canonical config.json and host-supplied project shape.
type ProjectConfig struct {
	Models      publicmodel.Config         `json:"models"`
	Runtime     RuntimeConfig              `json:"runtime"`
	Attachments ProjectAttachmentLimits    `json:"attachments,omitempty"`
	Extensions  map[string]json.RawMessage `json:"extensions,omitempty"`
}

// Validate checks the kernel project configuration and confirms any extension
// sections contain valid JSON.
func (c ProjectConfig) Validate() error {
	return toInternalProjectConfig(c).Validate()
}

// ConfigReloadResult reports whether ReloadProjectConfig applied immediately.
type ConfigReloadResult struct {
	Reloaded bool `json:"reloaded"`
}

// ExtensionEvent carries a namespaced durable or live event emitted by an
// externalized extension without adding domain fields to core.Event.
type ExtensionEvent struct {
	Extension string          `json:"extension"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Event is a structured runtime notification.
type Event struct {
	RequestID            string                    `json:"requestId,omitempty"`
	RequestAttempt       int                       `json:"requestAttempt,omitempty"`
	RequestChanges       []string                  `json:"requestChanges,omitempty"`
	Kind                 EventKind                 `json:"kind"`
	CommandID            string                    `json:"commandId,omitempty"`
	CommandStatus        publictool.CommandStatus  `json:"commandStatus,omitempty"`
	CommandExitCode      *int                      `json:"commandExitCode,omitempty"`
	ModelFailure         *publicmodel.Failure      `json:"modelFailure,omitempty"`
	Cursor               int64                     `json:"cursor,omitempty"`
	OccurredAt           time.Time                 `json:"occurredAt,omitempty"`
	QueueID              string                    `json:"queueId,omitempty"`
	TaskID               string                    `json:"taskId,omitempty"`
	InputExecutionID     string                    `json:"inputExecutionId,omitempty"`
	ParentExecutionID    string                    `json:"parentExecutionId,omitempty"`
	ExecutionID          string                    `json:"executionId,omitempty"`
	SessionID            string                    `json:"sessionId,omitempty"`
	Status               TaskStatus                `json:"status,omitempty"`
	BudgetReason         BudgetReason              `json:"budgetReason,omitempty"`
	ContextWindow        int64                     `json:"contextWindow,omitempty"`
	EstimatedInputTokens int64                     `json:"estimatedInputTokens,omitempty"`
	RequestDurationMs    int64                     `json:"requestDurationMs,omitempty"`
	Timing               RequestTiming             `json:"timing,omitzero"`
	Speed                GenerationMetrics         `json:"speed,omitzero"`
	Tool                 ToolCall                  `json:"tool,omitempty"`
	Usage                Usage                     `json:"usage,omitempty"`
	UsagePurpose         UsagePurpose              `json:"usagePurpose,omitempty"`
	Approval             *ApprovalRequest          `json:"approval,omitempty"`
	ApprovalID           string                    `json:"approvalId,omitempty"`
	Err                  string                    `json:"error,omitempty"`
	AgentID              string                    `json:"agentId,omitempty"`
	AgentName            string                    `json:"agentName,omitempty"`
	AgentRole            string                    `json:"agentRole,omitempty"`
	AgentTask            string                    `json:"agentTask,omitempty"`
	TeamRunID            string                    `json:"teamRunId,omitempty"`
	Provider             string                    `json:"provider,omitempty"`
	ModelProfile         string                    `json:"modelProfile,omitempty"`
	Model                string                    `json:"model,omitempty"`
	Stream               *ModelStreamEvent         `json:"stream,omitempty"`
	Compaction           *ContextCompactionDetails `json:"compaction,omitempty"`
	ToolRecovery         *ToolRecoveryRequest      `json:"toolRecovery,omitempty"`
	ExternalWait         *ExternalWaitInfo         `json:"externalWait,omitempty"`
	Extension            *ExtensionEvent           `json:"extension,omitempty"`
	MemoryStatus         string                    `json:"memoryStatus,omitempty"`
	MemoryIDs            []string                  `json:"memoryIds,omitempty"`
}

// ContextCompactionDetails describes a compaction lifecycle event.
type ContextCompactionDetails struct {
	FailureReason string `json:"failureReason,omitempty"`
	Stage         string `json:"stage"`
	Mode          string `json:"mode"`
	Reason        string `json:"reason"`
	Strategy      string `json:"strategy"`
	BeforeTokens  int64  `json:"beforeTokens"`
	AfterTokens   int64  `json:"afterTokens"`
	Threshold     int64  `json:"threshold"`
	Turns         int    `json:"turns"`
	Err           string `json:"error,omitempty"`
}

// CompactionResult describes what one compaction pass changed.
type CompactionResult struct {
	Turns          int    `json:"turns"`
	Before         int64  `json:"before_tokens"`
	After          int64  `json:"after_tokens"`
	Threshold      int64  `json:"threshold_tokens"`
	Backend        string `json:"backend,omitempty"`
	Mode           string `json:"mode"`
	Fallback       bool   `json:"fallback,omitempty"`
	FallbackReason string `json:"-"`
	Compacted      bool   `json:"compacted"`
}

// ModelStreamEvent carries a live-only model streaming delta.
type ModelStreamEvent struct {
	LiveTokensPerSecond float64 `json:"liveTokensPerSecond,omitempty"`
	RequestAttempt      int     `json:"requestAttempt,omitempty"`
	RequestID           string  `json:"requestId,omitempty"`
	Purpose             string  `json:"purpose,omitempty"`
	Type                string  `json:"type"`
	ItemID              string  `json:"itemId,omitempty"`
	OutputIndex         *int    `json:"outputIndex,omitempty"`
	Delta               string  `json:"delta,omitempty"`
	ToolCallID          string  `json:"toolCallId,omitempty"`
	ToolName            string  `json:"toolName,omitempty"`
	ToolArguments       string  `json:"toolArguments,omitempty"`
}

// ToolCall summarizes one tool call on a runtime event.
type ToolCall struct {
	ExecutionID  string                       `json:"executionId,omitempty"`
	Details      *publictool.ExecutionDetails `json:"-"`
	ID           string                       `json:"id,omitempty"`
	InvocationID string                       `json:"invocationId,omitempty"`
	AttemptID    string                       `json:"attemptId,omitempty"`
	AgentID      string                       `json:"agentId,omitempty"`
	Name         string                       `json:"name,omitempty"`
	Arguments    json.RawMessage              `json:"arguments,omitempty"`
	Duration     time.Duration                `json:"duration,omitempty"`
	Started      bool                         `json:"started,omitempty"`
	Recovered    bool                         `json:"recovered,omitempty"`
	Failed       bool                         `json:"failed,omitempty"`
	Canceled     bool                         `json:"canceled,omitempty"`
}

// ToolRecoveryRequest identifies an unknown-outcome tool invocation awaiting
// explicit host resolution.
type ToolRecoveryRequest struct {
	InvocationID string          `json:"invocationId"`
	CallID       string          `json:"callId"`
	AgentID      string          `json:"agentId"`
	Tool         string          `json:"tool"`
	Arguments    json.RawMessage `json:"arguments"`
	RetryAllowed bool            `json:"retryAllowed,omitempty"`
}

// ToolRecoveryRequiredError reports an invocation that must be resolved before resuming.
type ToolRecoveryRequiredError struct {
	InvocationID string
}

func (e *ToolRecoveryRequiredError) Error() string {
	return fmt.Sprintf("tool invocation %q has an unknown outcome; resolve it as retry or skip before resuming", e.InvocationID)
}

// TaskPausedError identifies a resumable task pause and its optional budget cause.
type TaskPausedError struct {
	BudgetReason BudgetReason
}

func (e *TaskPausedError) Error() string { return ErrTaskPaused.Error() }
func (e *TaskPausedError) Unwrap() error { return ErrTaskPaused }

// ApprovalRequest describes a tool execution waiting for user approval.
type ApprovalRequest struct {
	TurnPermission              PermissionMode        `json:"-"`
	ID                          string                `json:"id"`
	AgentID                     string                `json:"agentId"`
	Tool                        string                `json:"tool"`
	Arguments                   json.RawMessage       `json:"arguments"`
	PathGrant                   *publictool.PathGrant `json:"pathGrant,omitempty"`
	Reason                      string                `json:"reason,omitempty"`
	Fingerprint                 string                `json:"fingerprint,omitempty"`
	RequireExplicitConfirmation bool                  `json:"requireExplicitConfirmation,omitempty"`
}

// PendingModelRecovery identifies a saved model request awaiting recovery.
type PendingModelRecovery struct {
	RunID        string       `json:"runId"`
	InvocationID string       `json:"invocationId"`
	CallID       string       `json:"callId"`
	ExecutionID  string       `json:"executionId"`
	Failure      ModelFailure `json:"failure"`
}

// PendingRequest represents one durable item awaiting host resolution.
type PendingRequest struct {
	Kind          PendingRequestKind    `json:"kind"`
	ModelRecovery *PendingModelRecovery `json:"modelRecovery,omitempty"`
	Approval      *ApprovalRequest      `json:"approval,omitempty"`
	ToolRecovery  *ToolRecoveryRequest  `json:"toolRecovery,omitempty"`
	ExternalWait  *ExternalWaitInfo     `json:"externalWait,omitempty"`
}

// ExternalWaitInfo describes a durable tool suspension awaiting an external event.
type ExternalWaitInfo struct {
	ID           string          `json:"id"`
	WaitID       string          `json:"waitId"`
	RunID        string          `json:"runId,omitempty"`
	InvocationID string          `json:"invocationId,omitempty"`
	ExecutionID  string          `json:"executionId"`
	CallID       string          `json:"callId"`
	AgentID      string          `json:"agentId,omitempty"`
	Tool         string          `json:"tool"`
	Kind         string          `json:"kind,omitempty"`
	Reason       string          `json:"reason,omitempty"`
	ResumeAt     *time.Time      `json:"resumeAt,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	PauseTurn    bool            `json:"pauseTurn,omitempty"`
}

// ExternalWaitResult supplies the final outcome for a suspended external wait.
type ExternalWaitResult struct {
	Output      string                  `json:"output,omitempty"`
	ModelOutput *publicmodel.ToolOutput `json:"modelOutput,omitempty"`
	Err         string                  `json:"error,omitempty"`
}

// SessionSettings contains per-session overrides. Extension-owned settings live
// in Extensions and are validated/resolved by the configured SessionSettingsResolver.
type SessionSettings struct {
	PlanPermissionMode   string                     `json:"plan_permission_mode,omitempty"`
	ModelProfile         string                     `json:"model_profile"`
	ReasoningEffort      string                     `json:"reasoning_effort,omitempty"`
	FastMode             bool                       `json:"fast_mode,omitempty"`
	PermissionMode       string                     `json:"permission_mode,omitempty"`
	ContextWindow        *int64                     `json:"context_window,omitempty"`
	ReserveOutputTokens  *int64                     `json:"reserve_output_tokens,omitempty"`
	AutoCompact          *bool                      `json:"auto_compact,omitempty"`
	AutoCompactThreshold *float64                   `json:"auto_compact_threshold,omitempty"`
	Extensions           map[string]json.RawMessage `json:"extensions,omitempty"`
}

// ContextDefaults exposes project-level context values to frontends.
type ContextDefaults struct {
	ContextWindow        int64
	ReserveOutputTokens  int64
	AutoCompact          bool
	AutoCompactThreshold float64
}

// WindowFor applies explicit limits to a model's capacity.
func (d ContextDefaults) WindowFor(capacity int64, limits ...*int64) int64 {
	for _, limit := range limits {
		if limit != nil && *limit > 0 && (capacity <= 0 || *limit < capacity) {
			capacity = *limit
		}
	}
	if capacity > 0 {
		return capacity
	}
	return d.ContextWindow
}

// AttachmentLimits exposes effective project attachment limits to frontends.
type AttachmentLimits struct {
	MaxFiles      int
	MaxFileBytes  int64
	MaxTotalBytes int64
}

// ModelOption describes one configured model profile.
type ModelOption struct {
	CatalogOrder        int    `json:"-"`
	Profile             string `json:"profile"`
	Provider            string `json:"provider"`
	Model               string `json:"model"`
	DisplayName         string `json:"displayName,omitempty"`
	ContextWindow       int64  `json:"contextWindow,omitempty"`
	SupportsInputImages bool   `json:"supportsInputImages,omitempty"`
	SupportsFastMode    bool   `json:"supportsFastMode,omitempty"`
}

// Session contains durable conversation state.
type Session struct {
	ID                 string                       `json:"id"`
	Workspace          string                       `json:"workspace"`
	WorkspaceIdentity  string                       `json:"workspace_identity,omitempty"`
	RequiresRebind     bool                         `json:"requires_rebind,omitempty"`
	UpdatedAt          time.Time                    `json:"updated_at"`
	DataVersion        int                          `json:"data_version"`
	Title              string                       `json:"title"`
	Archived           bool                         `json:"archived"`
	Settings           SessionSettings              `json:"settings"`
	Analysis           *AnalysisMetadata            `json:"analysis,omitempty"`
	PathGrants         []publictool.PathGrant       `json:"path_grants,omitempty"`
	Approvals          []publictool.SessionApproval `json:"approvals,omitempty"`
	History            json.RawMessage              `json:"history,omitempty"`
	ModelContext       json.RawMessage              `json:"model_context,omitempty"`
	AgentContext       json.RawMessage              `json:"agent_context,omitempty"`
	ModelContextKey    string                       `json:"model_context_key,omitempty"`
	UsageRequests      []UsageRecord                `json:"usage_requests,omitempty"`
	AgentUsage         map[string]UsageTotals       `json:"agent_usage,omitempty"`
	AgentUsageComplete bool                         `json:"agent_usage_complete"`
	TaskUsage          UsageTotals                  `json:"task_usage,omitempty"`
	SessionUsage       UsageTotals                  `json:"session_usage,omitempty"`
}

// SessionIndexEntry holds lightweight session metadata without history.
type SessionIndexEntry struct {
	ID             string    `json:"id"`
	UpdatedAt      time.Time `json:"updated_at"`
	Title          string    `json:"title"`
	Archived       bool      `json:"archived"`
	RequiresRebind bool      `json:"requires_rebind,omitempty"`
}

// AnalysisMetadata links an analysis session to its source session and evidence.
type AnalysisMetadata struct {
	Kind              string `json:"kind"`
	SourceSessionID   string `json:"sourceSessionId"`
	SourceExecutionID string `json:"sourceExecutionId,omitempty"`
	ExecutionID       string `json:"executionId"`
	EvidenceDigest    string `json:"evidenceDigest"`
	Path              string `json:"path,omitempty"`
}

// SessionTaskSnapshot summarizes task status for one session.
type SessionTaskSnapshot struct {
	SessionID   string     `json:"sessionId"`
	Status      TaskStatus `json:"status"`
	ExecutionID string     `json:"executionId,omitempty"`
	QueueCount  int        `json:"queueCount,omitempty"`
}

// TaskInput carries a JSON-encoded task input payload.
type TaskInput struct {
	Raw json.RawMessage
}

// TaskRequest submits a synchronous task run.
type TaskRequest struct {
	SessionID              string
	Input                  TaskInput
	Model                  string
	MaxToolRounds          int
	Execution              ExecutionOptions
	PlanMode               bool
	PlanAuthorization      publictool.PlanAuthorization
	NoInteractiveDecisions bool
	ResponseText           *publicmodel.ResponseText
}

// TurnRequest submits a turn to a SessionRuntime.
type TurnRequest struct {
	PermissionMode         PermissionMode
	PermissionLimit        PermissionMode
	Input                  TaskInput
	RequireImageProfile    bool
	Model                  string
	MaxToolRounds          int
	Execution              ExecutionOptions
	PlanMode               bool
	PlanAuthorization      publictool.PlanAuthorization
	NoInteractiveDecisions bool
	SubmissionID           string
	SubmissionDigest       []byte
	ResponseText           *publicmodel.ResponseText
}

// TurnSubmission reports queue admission for a submitted turn.
type TurnSubmission struct {
	Status            SubmissionStatus `json:"status"`
	QueueID           string           `json:"queueId"`
	ExecutionID       string           `json:"executionId"`
	ParentExecutionID string           `json:"parentExecutionId,omitempty"`
	Position          int64            `json:"position"`
	ReplacedUserTurns int              `json:"replacedUserTurns,omitempty"`
}

// QueuedTurnState summarizes one queued turn in RuntimeState.
type QueuedTurnState struct {
	QueueID     string    `json:"queueId"`
	Position    int64     `json:"position"`
	ExecutionID string    `json:"executionId"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
}

// RuntimeState combines the current task state and queued turns for a session.
type RuntimeState struct {
	Task  TaskState         `json:"task"`
	Queue []QueuedTurnState `json:"queue"`
}

// TaskResult is the shared synchronous and asynchronous outcome shape.
type TaskResult struct {
	ModelFailure *ModelFailure   `json:"modelFailure,omitempty"`
	ExecutionID  string          `json:"executionId"`
	Status       TaskStatus      `json:"status"`
	Response     json.RawMessage `json:"response,omitempty"`
	BudgetReason BudgetReason    `json:"budgetReason,omitempty"`
}

// TurnResult is an alias to TaskResult within package core.
type TurnResult = TaskResult

// TaskState describes a task's current execution snapshot.
type TaskState struct {
	Status               TaskStatus       `json:"status"`
	SessionID            string           `json:"sessionId"`
	TaskID               string           `json:"taskId,omitempty"`
	ExecutionID          string           `json:"executionId,omitempty"`
	QueueID              string           `json:"queueId,omitempty"`
	ContextWindow        int64            `json:"contextWindow,omitempty"`
	ReserveOutputTokens  int64            `json:"reserveOutputTokens,omitempty"`
	AutoCompact          bool             `json:"autoCompact,omitempty"`
	AutoCompactThreshold float64          `json:"autoCompactThreshold,omitempty"`
	Goal                 string           `json:"goal,omitempty"`
	MaxToolRounds        int              `json:"maxToolRounds,omitempty"`
	ModelOverride        string           `json:"modelOverride,omitempty"`
	ModelProfile         string           `json:"modelProfile,omitempty"`
	Provider             string           `json:"provider,omitempty"`
	Model                string           `json:"model,omitempty"`
	ReasoningEffort      string           `json:"reasoningEffort,omitempty"`
	Execution            ExecutionOptions `json:"execution,omitempty"`
}

// ExecutionOptions configures limits and timeouts for one Agent run.
type ExecutionOptions struct {
	ModelMaxAttempts int           `json:"model_max_attempts,omitempty"`
	MaxSteps         int           `json:"max_steps,omitempty"`
	MaxInvocations   int           `json:"max_invocations,omitempty"`
	MaxConcurrency   int           `json:"max_concurrency,omitempty"`
	ModelTimeout     time.Duration `json:"model_timeout,omitempty"`
	ToolTimeout      time.Duration `json:"tool_timeout,omitempty"`
	JoinTimeout      time.Duration `json:"join_timeout,omitempty"`
	TokenBudget      int64         `json:"token_budget,omitempty"`
}

// Usage reports token usage for a single model request.
type Usage struct {
	InputTokens         int64              `json:"input_tokens"`
	InputTokensDetails  TokenInputDetails  `json:"input_tokens_details"`
	OutputTokens        int64              `json:"output_tokens"`
	OutputTokensDetails TokenOutputDetails `json:"output_tokens_details"`
	TotalTokens         int64              `json:"total_tokens"`
}

// TokenInputDetails breaks down cached input tokens.
type TokenInputDetails struct {
	CachedTokens        int64 `json:"cached_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
	CacheWriteTokens    int64 `json:"cache_write_tokens,omitempty"`
}

// TokenOutputDetails breaks down reasoning output tokens.
type TokenOutputDetails struct {
	ReasoningTokens int64 `json:"reasoning_tokens"`
}

// RequestTiming describes latency and throughput for one provider attempt.
type RequestTiming struct {
	RequestDurationMs    int64   `json:"requestDurationMs,omitempty"`
	TTFTMs               *int64  `json:"ttftMs,omitempty"`
	GenerationDurationMs int64   `json:"generationDurationMs,omitempty"`
	GenerationTokens     float64 `json:"generationTokens,omitempty"`
	Estimated            bool    `json:"estimated,omitempty"`
}

// GenerationMetrics accumulates settled generation metrics for an agent and model.
type GenerationMetrics struct {
	Provider             string  `json:"provider,omitempty"`
	Model                string  `json:"model,omitempty"`
	Valid                int64   `json:"valid,omitempty"`
	Skipped              int64   `json:"skipped,omitempty"`
	Version              int     `json:"version,omitempty"`
	ExecutionID          string  `json:"executionId"`
	Requests             int64   `json:"requests"`
	OutputTokens         int64   `json:"outputTokens"`
	ReasoningTokens      int64   `json:"reasoningTokens"`
	TimedOutputTokens    int64   `json:"timedOutputTokens,omitempty"`
	RequestDurationMs    int64   `json:"requestDurationMs,omitempty"`
	GenerationTokens     float64 `json:"generationTokens,omitempty"`
	GenerationDurationMs int64   `json:"generationDurationMs,omitempty"`
	TTFTSamples          int64   `json:"ttftSamples,omitempty"`
	TotalTTFTMs          int64   `json:"totalTTFTMs,omitempty"`
	AverageTTFTMs        float64 `json:"averageTTFTMs,omitempty"`
	GenerationTPS        float64 `json:"generationTPS,omitempty"`
	ThroughputTPS        float64 `json:"throughputTPS,omitempty"`
	Estimated            bool    `json:"estimated,omitempty"`
}

// UsageRecord records one settled model request.
type UsageRecord struct {
	ExecutionID          string        `json:"execution_id,omitempty"`
	Timing               RequestTiming `json:"timing,omitzero"`
	RequestID            string        `json:"request_id,omitempty"`
	RequestAttempt       int           `json:"request_attempt,omitempty"`
	RequestChanges       []string      `json:"request_changes,omitempty"`
	Request              int           `json:"request"`
	Usage                Usage         `json:"usage"`
	EstimatedInputTokens int64         `json:"estimated_input_tokens,omitempty"`
	Available            bool          `json:"available"`
	ContextWindow        int64         `json:"context_window,omitempty"`
	AgentID              string        `json:"agent_id,omitempty"`
	Purpose              UsagePurpose  `json:"purpose,omitempty"`
	Provider             string        `json:"provider,omitempty"`
	ModelProfile         string        `json:"model_profile,omitempty"`
	Model                string        `json:"model,omitempty"`
}

// UsageTotals accumulates usage metrics across requests.
type UsageTotals struct {
	Speeds         map[string]GenerationMetrics `json:"speeds,omitempty"`
	Speed          GenerationMetrics            `json:"speed,omitzero"`
	Requests       int                          `json:"requests"`
	Measured       int                          `json:"measured"`
	Input          int64                        `json:"input"`
	EstimatedInput int64                        `json:"estimated_input,omitempty"`
	Output         int64                        `json:"output"`
	Reasoning      int64                        `json:"reasoning"`
	Total          int64                        `json:"total"`
	Cached         int64                        `json:"cached"`
	CacheCreation  int64                        `json:"cache_creation,omitempty"`
	CacheWrite     int64                        `json:"cache_write,omitempty"`
}

// ContextCompactionRequest supplies request state to a custom ContextCompactor.
type ContextCompactionRequest struct {
	Request             publicmodel.ModelRequest
	ContextWindow       int64
	ReserveOutputTokens int64
	Ratio               float64
	MeasuredInputTokens int64
	HostContext         string
	Force               bool
	Reason              string
	Summarize           func(ctx context.Context, request publicmodel.ModelRequest) (string, error)
}

// ContextCompactor customizes context compaction.
type ContextCompactor interface {
	Compact(ctx context.Context, req ContextCompactionRequest) (CompactionResult, error)
}

// ContextCompactionTrigger is an optional capability on ContextCompactor.
type ContextCompactionTrigger interface {
	ShouldCompact(req ContextCompactionRequest) bool
}

// ProjectInstruction is one workspace-relative instruction snapshot.
type ProjectInstruction struct {
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
}

// InstructionLoadRequest describes when workspace instructions are loaded.
type InstructionLoadRequest struct {
	SessionID   string
	ExecutionID string
	AgentID     string
	ToolName    string
	ToolArgs    json.RawMessage
	Existing    []ProjectInstruction
}

// InstructionProvider replaces default instruction discovery.
type InstructionProvider interface {
	LoadInstructions(ctx context.Context, req InstructionLoadRequest) ([]ProjectInstruction, error)
}

// RuntimeContextInput describes task inputs for prompt assembly.
type RuntimeContextInput struct {
	SessionID              string
	ExecutionID            string
	AgentID                string
	PermissionMode         string
	PlanMode               bool
	NoInteractiveDecisions bool
	Goal                   string
	PersonalInstructions   string
	ProjectInstructions    []ProjectInstruction
	VisibleTools           []string
	DefaultSystemPrompt    string
	DefaultRuntimeContext  string
}

// RuntimeContextOutput replaces system prompt and/or runtime context.
type RuntimeContextOutput struct {
	SystemPrompt   string
	RuntimeContext string
}

// RuntimeContextBuilder customizes system prompt and runtime context assembly.
type RuntimeContextBuilder interface {
	BuildContext(ctx context.Context, input RuntimeContextInput) (RuntimeContextOutput, error)
}

// ModelRetryAction determines how a failed model attempt proceeds.
type ModelRetryAction string

const (
	ModelRetryFail  ModelRetryAction = "fail"
	ModelRetryWait  ModelRetryAction = "retry"
	ModelRetryPause ModelRetryAction = "pause"
)

// ModelRetryDecision specifies the outcome chosen by a ModelRetryPolicy.
type ModelRetryDecision struct {
	Action   ModelRetryAction
	Delay    time.Duration
	Category publicmodel.ErrorCategory
}

// ModelRetryInput provides error and attempt metadata to ModelRetryPolicy.
type ModelRetryInput struct {
	SessionID       string
	ExecutionID     string
	AgentID         string
	Model           string
	Provider        string
	Attempt         int
	MaxAttempts     int
	StreamStarted   bool
	Deadline        time.Time
	HasDeadline     bool
	Err             error
	RequestErr      *publicmodel.RequestError
	DefaultDecision ModelRetryDecision
}

// ModelRetryPolicy customizes error classification, backoff, retry, and recovery.
type ModelRetryPolicy interface {
	EvaluateRetry(ctx context.Context, input ModelRetryInput) ModelRetryDecision
}
