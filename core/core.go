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
// Replaceable implementations register through extension slots. Config.Require
// lists the capabilities each slot must declare, and startup fails when one is
// missing. A requested sandbox restriction that the OS cannot enforce fails
// explicitly instead of falling back to direct execution.
package core

import (
	"encoding/json"
	profiles "github.com/afterlune/lune/core/permissions"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/mcp"
	"github.com/afterlune/lune/core/internal/mcpapi"
	coreruntime "github.com/afterlune/lune/core/internal/runtime"
	"github.com/afterlune/lune/core/internal/sandbox"
	runtimetool "github.com/afterlune/lune/core/internal/tool"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/storage"
	publictool "github.com/afterlune/lune/core/tool"
)

const (
	CommandRunning     = coreruntime.CommandRunning
	CommandStopping    = coreruntime.CommandStopping
	CommandSucceeded   = coreruntime.CommandSucceeded
	CommandFailed      = coreruntime.CommandFailed
	CommandCancelled   = coreruntime.CommandCancelled
	CommandTimedOut    = coreruntime.CommandTimedOut
	CommandInterrupted = coreruntime.CommandInterrupted
)

const (
	BudgetMaxSteps       = coreruntime.BudgetMaxSteps
	BudgetMaxInvocations = coreruntime.BudgetMaxInvocations
	BudgetMaxTokens      = coreruntime.BudgetMaxTokens
)

const (
	UsagePurposeMain       = coreruntime.UsagePurposeMain
	UsagePurposeCompaction = coreruntime.UsagePurposeCompaction
	UsagePurposeTeam       = coreruntime.UsagePurposeTeam
)

const (
	DefaultAutoCompactThreshold    = coreruntime.DefaultAutoCompactThreshold
	DefaultAttachmentMaxFiles      = coreruntime.DefaultAttachmentMaxFiles
	DefaultAttachmentMaxFileBytes  = coreruntime.DefaultAttachmentMaxFileBytes
	DefaultAttachmentMaxTotalBytes = coreruntime.DefaultAttachmentMaxTotalBytes
	CurrentSessionDataVersion      = coreruntime.CurrentSessionDataVersion
)

const (
	EventTaskStarted              = coreruntime.EventTaskStarted
	EventTaskFinished             = coreruntime.EventTaskFinished
	EventTaskDiscarded            = coreruntime.EventTaskDiscarded
	EventTaskQueued               = coreruntime.EventTaskQueued
	EventRuntimeStreamFailed      = coreruntime.EventRuntimeStreamFailed
	EventRuntimeReplayComplete    = coreruntime.EventRuntimeReplayComplete
	EventCommandStarted           = coreruntime.EventCommandStarted
	EventCommandFinished          = coreruntime.EventCommandFinished
	EventToolStarted              = coreruntime.EventToolStarted
	EventToolFinished             = coreruntime.EventToolFinished
	EventToolDetails              = coreruntime.EventToolDetails
	EventUsage                    = coreruntime.EventUsage
	EventApprovalRequired         = coreruntime.EventApprovalRequired
	EventApprovalCancelled        = coreruntime.EventApprovalCancelled
	EventUserQuestionRequired     = coreruntime.EventUserQuestionRequired
	EventUserInteractionRequired  = coreruntime.EventUserInteractionRequired
	EventUserInteractionCancelled = coreruntime.EventUserInteractionCancelled
	EventAgentStarted             = coreruntime.EventAgentStarted
	EventAgentFinished            = coreruntime.EventAgentFinished
	EventModelRetry               = coreruntime.EventModelRetry
	EventModelRecoveryRequired    = coreruntime.EventModelRecoveryRequired
	EventModelRecoveryResumed     = coreruntime.EventModelRecoveryResumed
	EventModelStream              = coreruntime.EventModelStream
	EventContextCompaction        = coreruntime.EventContextCompaction
	EventToolRecoveryRequired     = coreruntime.EventToolRecoveryRequired
	EventExecutionBlocked         = coreruntime.EventExecutionBlocked
	EventConfigReloaded           = coreruntime.EventConfigReloaded
	EventMCPOverrideChanged       = coreruntime.EventMCPOverrideChanged
	EventSubagentDispatchRequired = coreruntime.EventSubagentDispatchRequired
	EventExternalWaitRequired     = coreruntime.EventExternalWaitRequired
	EventExtension                = coreruntime.EventExtension
)

const (
	PendingModelRecoveryRequest    = coreruntime.PendingModelRecoveryRequest
	PendingApproval                = coreruntime.PendingApproval
	PendingUserQuestion            = coreruntime.PendingUserQuestion
	PendingUserInteraction         = coreruntime.PendingUserInteraction
	PendingToolRecovery            = coreruntime.PendingToolRecovery
	PendingExecutionBlocker        = coreruntime.PendingExecutionBlocker
	PendingSubagentDispatchRequest = coreruntime.PendingSubagentDispatchRequest
	PendingExternalWaitRequest     = coreruntime.PendingExternalWaitRequest
)

const (
	PermissionReadOnly   = coreruntime.PermissionReadOnly
	PermissionWorkspace  = coreruntime.PermissionWorkspace
	PermissionFullAccess = coreruntime.PermissionFullAccess
)

const (
	PlanImplementSameContext = coreruntime.PlanImplementSameContext
	PlanImplementNewContext  = coreruntime.PlanImplementNewContext
)

const (
	StartIfIdle = coreruntime.StartIfIdle
	QueueInput  = coreruntime.QueueInput
	SteerInput  = coreruntime.SteerInput
)

const (
	SubmissionAccepted = coreruntime.SubmissionAccepted
	SubmissionQueued   = coreruntime.SubmissionQueued
)

const (
	TaskIdle      = coreruntime.TaskIdle
	TaskQueued    = coreruntime.TaskQueued
	TaskRunning   = coreruntime.TaskRunning
	TaskPaused    = coreruntime.TaskPaused
	TaskCompleted = coreruntime.TaskCompleted
	TaskFailed    = coreruntime.TaskFailed
	TaskCancelled = coreruntime.TaskCancelled
	TaskDiscarded = coreruntime.TaskDiscarded
)

const (
	ToolRecoveryRetry = coreruntime.ToolRecoveryRetry
	ToolRecoverySkip  = coreruntime.ToolRecoverySkip
)

var (
	ErrPlanUnavailable            = coreruntime.ErrPlanUnavailable
	ErrPlanOutdated               = coreruntime.ErrPlanOutdated
	ErrSessionBusy                = coreruntime.ErrSessionBusy
	ErrSessionNotFound            = coreruntime.ErrSessionNotFound
	ErrTaskPaused                 = coreruntime.ErrTaskPaused
	ErrTurnNotFound               = coreruntime.ErrTurnNotFound
	ErrQueuedTurnStarted          = coreruntime.ErrQueuedTurnStarted
	ErrMCPServerLifecycleChanged  = coreruntime.ErrMCPServerLifecycleChanged
	ErrModelRetryNotReady         = coreruntime.ErrModelRetryNotReady
	ErrSessionInUse               = coreruntime.ErrSessionInUse
	ErrToolInvocationPersistence  = coreruntime.ErrToolInvocationPersistence
	ErrUserInteractionUnsupported = coreruntime.ErrUserInteractionUnsupported
	ErrAuthorizationRequired      = mcp.ErrAuthorizationRequired
	ErrCredentialNotFound         = mcp.ErrCredentialNotFound
)

type BrowserOpener = mcp.BrowserOpener
type CredentialStorage = mcp.CredentialStorage
type KeyringStorage = mcp.KeyringStorage
type MemoryCredentialStorage = mcp.MemoryCredentialStorage
type HeadlessBrowserOpener = mcp.HeadlessBrowserOpener
type SystemBrowserOpener = mcp.SystemBrowserOpener

// NewMemoryCredentialStorage creates an in-memory credential storage for testing and headless usage.
func NewMemoryCredentialStorage() *MemoryCredentialStorage {
	return mcp.NewMemoryCredentialStorage()
}

type BuiltInToolSet = coreruntime.BuiltInToolSet

const (
	BuiltInToolsAll  = coreruntime.BuiltInToolsAll
	BuiltInToolsWeb  = coreruntime.BuiltInToolsWeb
	BuiltInToolsNone = coreruntime.BuiltInToolsNone
)

type ApprovalRequest = coreruntime.ApprovalRequest
type AttachmentLimits = coreruntime.AttachmentLimits
type BudgetReason = coreruntime.BudgetReason
type CommandInfo = coreruntime.CommandInfo
type CommandOptions = coreruntime.CommandOptions
type CommandOutput = coreruntime.CommandOutput
type CommandReadOptions = coreruntime.CommandReadOptions
type CommandStatus = coreruntime.CommandStatus
type Config = coreruntime.Config
type Capability = coreruntime.Capability
type ConfigReloadResult = coreruntime.ConfigReloadResult
type ContextCompactionDetails = coreruntime.ContextCompactionDetails
type CompactionResult = coreruntime.CompactionResult
type ContextDefaults = coreruntime.ContextDefaults
type Core = coreruntime.Core
type Event = coreruntime.Event
type ExtensionEvent = coreruntime.ExtensionEvent
type ExtensionDiagnostic = coreruntime.ExtensionDiagnostic
type EventKind = coreruntime.EventKind
type ExecutionBlocker = coreruntime.ExecutionBlocker
type ExecutionOptions = coreruntime.ExecutionOptions
type MCPPrompt = coreruntime.MCPPrompt
type MCPPromptArgument = coreruntime.MCPPromptArgument
type MCPPromptResult = coreruntime.MCPPromptResult
type MCPResource = coreruntime.MCPResource
type MCPResourceTemplate = coreruntime.MCPResourceTemplate
type MCPServerStatus = coreruntime.MCPServerStatus
type MCPOverrideChange = coreruntime.MCPOverrideChange
type MCPServerConfig = projectconfig.MCPServerConfig
type MCPTransport = projectconfig.MCPTransport

// MCPFactory constructs the MCP manager and receives a callback to publish its tools.
type MCPFactory = mcpapi.Factory

// MCPManager implements MCP operations and lifecycle. Implementations can use
// the contract types exported by the adapters/mcp package.
type MCPManager = mcpapi.Manager

// MCPManagerOptions contains the startup configuration for the manager.
type MCPManagerOptions = mcpapi.Options

const (
	MCPTransportStdio          MCPTransport = "stdio"
	MCPTransportStreamableHTTP MCPTransport = "streamable-http"
)

type MemoryConfig = coreruntime.MemoryConfig
type ModelFailure = coreruntime.ModelFailure
type ModelOption = coreruntime.ModelOption
type ModelStreamEvent = coreruntime.ModelStreamEvent
type PendingModelRecovery = coreruntime.PendingModelRecovery
type PendingRequest = coreruntime.PendingRequest
type PendingRequestKind = coreruntime.PendingRequestKind
type PermissionProvider = profiles.Provider
type PermissionProfile = profiles.Mode
type PermissionMode = coreruntime.PermissionMode
type ProjectConfig = projectconfig.ProjectConfig
type ProjectRuntimeConfig = projectconfig.RuntimeConfig
type ProjectAttachmentLimits = projectconfig.AttachmentLimits
type PlanAuthorization = coreruntime.PlanAuthorization
type PlanImplementation = coreruntime.PlanImplementation
type PlanImplementationMode = coreruntime.PlanImplementationMode
type PlanImplementationOptions = coreruntime.PlanImplementationOptions
type ProposedPlan = coreruntime.ProposedPlan
type QueuedTurnState = coreruntime.QueuedTurnState
type ResponseText = publicmodel.ResponseText
type ResponseTextFormat = publicmodel.ResponseTextFormat

const (
	TextFormatText       = publicmodel.TextFormatText
	TextFormatJSONObject = publicmodel.TextFormatJSONObject
	TextFormatJSONSchema = publicmodel.TextFormatJSONSchema
)

type RuntimeState = coreruntime.RuntimeState
type Session = coreruntime.Session
type SessionIndexEntry = coreruntime.SessionIndexEntry
type AnalysisMetadata = coreruntime.AnalysisMetadata
type SessionTaskSnapshot = coreruntime.SessionTaskSnapshot
type SessionRuntime = coreruntime.SessionRuntime
type SessionSettings = coreruntime.SessionSettings
type OrchestratorSettings = coreruntime.OrchestratorSettings
type RoleModel = coreruntime.RoleModel
type SessionApproval = coreruntime.SessionApproval
type Goal = coreruntime.Goal
type GoalStatus = coreruntime.GoalStatus
type GoalCreateOptions = coreruntime.GoalCreateOptions
type GoalResumeOptions = coreruntime.GoalResumeOptions

const (
	GoalActive             = coreruntime.GoalActive
	GoalPaused             = coreruntime.GoalPaused
	GoalBlocked            = coreruntime.GoalBlocked
	GoalBudgetLimited      = coreruntime.GoalBudgetLimited
	GoalComplete           = coreruntime.GoalComplete
	EventGoalUpdated       = coreruntime.EventGoalUpdated
	EventGoalCleared       = coreruntime.EventGoalCleared
	EventTaskInputInjected = coreruntime.EventTaskInputInjected
)

type SubmissionMode = coreruntime.SubmissionMode
type SubmissionStatus = coreruntime.SubmissionStatus
type TaskInput = coreruntime.TaskInput
type TaskPausedError = coreruntime.TaskPausedError
type TaskRequest = coreruntime.TaskRequest
type TaskResult = coreruntime.TaskResult
type TaskState = coreruntime.TaskState
type TaskStatus = coreruntime.TaskStatus
type TokenInputDetails = coreruntime.TokenInputDetails
type TokenOutputDetails = coreruntime.TokenOutputDetails
type ToolCall = coreruntime.ToolCall
type ToolRecoveryDecision = coreruntime.ToolRecoveryDecision
type ToolRecoveryRequest = coreruntime.ToolRecoveryRequest
type ToolRecoveryRequiredError = coreruntime.ToolRecoveryRequiredError
type TurnRequest = coreruntime.TurnRequest
type TurnResult = coreruntime.TurnResult
type TurnSubmission = coreruntime.TurnSubmission
type Usage = coreruntime.Usage
type UsageRecord = coreruntime.UsageRecord
type GenerationMetrics = coreruntime.GenerationMetrics
type RequestTiming = coreruntime.RequestTiming
type UsageTotals = coreruntime.UsageTotals
type UsagePurpose = coreruntime.UsagePurpose
type SessionStore = storage.SessionStore
type GraphStore = storage.GraphStore
type EventBroker = storage.EventBroker
type EventSubscription = storage.EventSubscription
type LeaseGuard = storage.LeaseGuard
type Lease = storage.Lease
type ControlChannel = storage.ControlChannel
type ControlSignal = storage.ControlSignal
type ControlSignalKind = storage.ControlSignalKind

const (
	ControlInterrupt = storage.ControlInterrupt
	ControlWakeQueue = storage.ControlWakeQueue
)

var ErrLeaseLost = storage.ErrLeaseLost

var ErrGraphUpgradeRequired = storage.ErrGraphUpgradeRequired

type PermissionDecisionKind = publictool.PermissionDecisionKind

const (
	PermissionAllow           = publictool.PermissionAllow
	PermissionDeny            = publictool.PermissionDeny
	PermissionRequireApproval = publictool.PermissionRequireApproval
)

type PermissionEvaluation = publictool.PermissionEvaluation
type PermissionVerdict = publictool.PermissionVerdict
type PermissionPolicy = publictool.PermissionPolicy
type ToolVisibilityPolicy = publictool.ToolVisibilityPolicy
type ToolInvocation = publictool.ToolInvocation
type ToolInvoker = publictool.ToolInvoker
type ToolInterceptor = publictool.Interceptor
type SuspendError = publictool.SuspendError

type ExternalWaitInfo = coreruntime.ExternalWaitInfo
type ExternalWaitResult = coreruntime.ExternalWaitResult

type SubagentAssignment = coreruntime.SubagentAssignment
type SubagentBranchPlan = coreruntime.SubagentBranchPlan
type SubagentBranchInfo = coreruntime.SubagentBranchInfo
type SubagentScheduler = coreruntime.SubagentScheduler
type SubagentProviderResolver = coreruntime.SubagentProviderResolver
type SubagentResult = coreruntime.SubagentResult
type SubagentDispatchTask = coreruntime.SubagentDispatchTask
type SubagentDispatchRequest = coreruntime.SubagentDispatchRequest
type SubagentDispatchInfo = coreruntime.SubagentDispatchInfo
type AsyncSubagentDispatcher = coreruntime.AsyncSubagentDispatcher

type ContextCompactionRequest = coreruntime.ContextCompactionRequest
type ContextCompactor = coreruntime.ContextCompactor
type ContextCompactionTrigger = coreruntime.ContextCompactionTrigger
type ProjectInstruction = coreruntime.ProjectInstruction
type InstructionLoadRequest = coreruntime.InstructionLoadRequest
type InstructionProvider = coreruntime.InstructionProvider
type RuntimeContextInput = coreruntime.RuntimeContextInput
type RuntimeContextOutput = coreruntime.RuntimeContextOutput
type RuntimeContextBuilder = coreruntime.RuntimeContextBuilder
type ModelRetryAction = coreruntime.ModelRetryAction

const (
	ModelRetryFail  = coreruntime.ModelRetryFail
	ModelRetryWait  = coreruntime.ModelRetryWait
	ModelRetryPause = coreruntime.ModelRetryPause
)

type ModelRetryInput = coreruntime.ModelRetryInput
type ModelRetryDecision = coreruntime.ModelRetryDecision
type ModelRetryPolicy = coreruntime.ModelRetryPolicy

type UserInteractionRequest = coreruntime.UserInteractionRequest
type UserQuestionOption = coreruntime.UserQuestionOption
type UserQuestionItem = coreruntime.UserQuestionItem
type UserQuestionResponse = coreruntime.UserQuestionResponse
type UserQuestionDraft = coreruntime.UserQuestionDraft
type UserQuestionDraftResponse = coreruntime.UserQuestionDraftResponse
type UserQuestionAnswer = coreruntime.UserQuestionAnswer
type UserQuestionRequest = coreruntime.UserQuestionRequest

// New constructs a Core runtime with tools and MCP. Callers supply model
// protocol adapters (for example via adapters/model.WithOverrides) in Config.
func New(config Config) (*Core, error) {
	if config.MCPFactory == nil {
		config.MCPFactory = mcp.NewForRuntime
	}
	return coreruntime.NewWithRegistry(config, func(workspace string, opts ...runtimetool.RegistryOptions) (*runtimetool.Registry, error) {
		return runtimetool.NewRegistryWithBuiltIns(workspace, config.BuiltInTools, opts...)
	})
}

// DefaultProjectConfig returns default project settings for a host-owned
// configuration source.
func DefaultProjectConfig() ProjectConfig { return projectconfig.DefaultProjectConfig() }

// ValidateModelConfig validates project model providers and profiles against
// the supplied protocol adapters.
func ValidateModelConfig(project ProjectConfig, adapters []publicmodel.ProtocolAdapter) error {
	return coreruntime.ValidateModelConfig(project, adapters)
}

// NewTaskInput creates a task input from any JSON-serializable value.
func NewTaskInput[T any](value T) (TaskInput, error) { return coreruntime.NewTaskInput(value) }

// ParseTaskInput parses command-line text as JSON input or plain text.
func ParseTaskInput(line string) (TaskInput, error) { return coreruntime.ParseTaskInput(line) }

// MigrateSessionPayload upgrades a persisted session JSON payload to the
// current Core session format for use with offline storage upgraders.
func MigrateSessionPayload(data json.RawMessage) (json.RawMessage, error) {
	return coreruntime.MigrateSessionPayload(data)
}

// SandboxDiagnostics describes the active OS sandbox backend and fallback status.
type SandboxDiagnostics = sandbox.DiagnosticsInfo

// InspectSandbox returns capability diagnostics for the current OS sandbox.
func InspectSandbox() SandboxDiagnostics {
	return sandbox.Diagnostics()
}
