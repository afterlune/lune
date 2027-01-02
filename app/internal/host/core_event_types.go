package core

import (
	"encoding/json"
	"time"

	runtimepermission "github.com/afterlune/lune/app/internal/host/internal/tool"
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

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
	EventToolSkipped           EventKind = "tool_skipped"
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

// ExtensionEvent carries a namespaced durable or live event emitted by an
// externalized extension without adding domain fields to core.Event.
type ExtensionEvent struct {
	Extension string          `json:"extension"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// Event is a structured runtime notification. Arguments and response payloads
// are transient; clients should not persist or log them without sanitizing.
type Event struct {
	Team            *AgentReport             `json:"team,omitempty"`
	RequestID       string                   `json:"requestId,omitempty"`
	RequestAttempt  int                      `json:"requestAttempt,omitempty"`
	RequestChanges  []string                 `json:"requestChanges,omitempty"`
	Kind            EventKind                `json:"kind"`
	CommandID       string                   `json:"commandId,omitempty"`
	CommandStatus   publictool.CommandStatus `json:"commandStatus,omitempty"`
	CommandExitCode *int                     `json:"commandExitCode,omitempty"`
	ModelFailure    *publicmodel.Failure     `json:"modelFailure,omitempty"`
	// Cursor is non-zero for events written to the durable runtime event log.
	// Model stream deltas are live-only and have a zero cursor.
	Cursor int64 `json:"cursor,omitempty"`
	// OccurredAt is set for events recorded in the durable runtime event log.
	OccurredAt time.Time `json:"occurredAt,omitempty"`
	// QueueID identifies an accepted queued turn until it starts or is discarded.
	QueueID string `json:"queueId,omitempty"`
	TaskID  string `json:"taskId,omitempty"`
	// InputExecutionID identifies a queued user message consumed by an active execution.
	InputExecutionID string `json:"inputExecutionId,omitempty"`
	// ParentExecutionID identifies the active execution that will consume a queued input.
	ParentExecutionID string `json:"parentExecutionId,omitempty"`
	// ExecutionID remains stable when a paused task resumes with a new TaskID.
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
	UsageUpdate          *UsageUpdate              `json:"usageUpdate,omitempty"`
	Usage                Usage                     `json:"usage,omitempty"`
	UsagePurpose         UsagePurpose              `json:"usagePurpose,omitempty"`
	Approval             *ApprovalRequest          `json:"approval,omitempty"`
	ApprovalID           string                    `json:"approvalId,omitempty"`
	Err                  string                    `json:"error,omitempty"`
	AgentID              string                    `json:"agentId,omitempty"`
	AgentName            string                    `json:"agentName,omitempty"`
	AgentRole            string                    `json:"agentRole,omitempty"`
	AgentTask            string                    `json:"agentTask,omitempty"`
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

type ContextCompactionDetails struct {
	FailureReason string `json:"failureReason,omitempty"`
	Stage         string `json:"stage"`
	Backend       string `json:"backend"`
	Reason        string `json:"reason"`
	Strategy      string `json:"strategy"`
	BeforeTokens  int64  `json:"beforeTokens"`
	AfterTokens   int64  `json:"afterTokens"`
	Threshold     int64  `json:"threshold"`
	Turns         int    `json:"turns"`
	Err           string `json:"error,omitempty"`
}

type ModelStreamEvent struct {
	StreamID string `json:"streamId,omitempty"`
	Sequence uint64 `json:"sequence,omitempty"`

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

// ToolFailed reports an unsuccessful tool or command outcome. A nonzero
// exit can be a valid tool response even when the command itself failed.
func (e Event) ToolFailed() bool {
	if e.Tool.Outcome != "" {
		return (publicmodel.ToolOutcome{Kind: e.Tool.Outcome}).Failed()
	}
	return e.Tool.Failed || e.Tool.Canceled || e.CommandStatus.Failed(e.CommandExitCode)
}

type ToolCall struct {
	// DeviceReceipt retains signed evidence on the committed finish event.
	// The model receives only the verified digest and size.
	DeviceReceipt json.RawMessage              `json:"deviceReceipt,omitempty"`
	Outcome       string                       `json:"outcome,omitempty"`
	ExecutionID   string                       `json:"executionId,omitempty"`
	Details       *publictool.ExecutionDetails `json:"-"`
	ID            string                       `json:"id,omitempty"`
	// InvocationID remains stable across explicit recovery retries.
	InvocationID string          `json:"invocationId,omitempty"`
	AttemptID    string          `json:"attemptId,omitempty"`
	AgentID      string          `json:"agentId,omitempty"`
	Name         string          `json:"name,omitempty"`
	Arguments    json.RawMessage `json:"arguments,omitempty"`
	Duration     time.Duration   `json:"duration,omitempty"`
	Skipped      bool            `json:"skipped,omitempty"`
	Started      bool            `json:"started,omitempty"`
	Recovered    bool            `json:"recovered,omitempty"`
	Failed       bool            `json:"failed,omitempty"`
	Canceled     bool            `json:"canceled,omitempty"`
}

type ToolRecoveryDecision string

// ToolRecoveryResolution records one decision. Output is required only for
// resolve and is treated as host-provided text, never as a new invocation.
type ToolRecoveryResolution struct {
	Decision ToolRecoveryDecision `json:"decision"`
	Output   string               `json:"output,omitempty"`
}

const (
	ToolRecoveryRetry   ToolRecoveryDecision = "retry"
	ToolRecoverySkip    ToolRecoveryDecision = "skip"
	ToolRecoveryResolve ToolRecoveryDecision = "resolve"
)

type ToolRecoveryRequest struct {
	owner        string
	InvocationID string          `json:"invocationId"`
	CallID       string          `json:"callId"`
	AgentID      string          `json:"agentId"`
	Tool         string          `json:"tool"`
	Arguments    json.RawMessage `json:"arguments"`
	RetryAllowed bool            `json:"retryAllowed,omitempty"`
}

type ApprovalRequest struct {
	// TurnPermission is the pinned mode, available to in-process consumers only.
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

type pendingApproval struct {
	response         chan publictool.ApprovalDecision
	request          ApprovalRequest
	pathGrants       *runtimepermission.SessionPathGrantStore
	sessionApprovals *runtimepermission.SessionApprovalStore
	identity         publictool.CallIdentity
}
