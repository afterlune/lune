package agentloop

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/ext"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/model/cachewire"
	"github.com/afterlune/lune/app/internal/host/observe"
	"github.com/afterlune/lune/app/internal/host/storage"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
	"github.com/afterlune/lune/app/internal/modelruntime"
)

const ToolApprovalContinuation = "tool_approval"
const ModelRecoveryContinuation = "model_recovery"
const TokenBudgetContinuation = lune.BudgetWait
const ExternalWaitContinuation = "external_wait"

// CurrentTaskSettingsVersion identifies the task-settings snapshot stored in checkpoints.
const CurrentTaskSettingsVersion = 17

// Requester sends one Responses API request without managing history or tools.
type Requester interface {
	CreateResponse(context.Context, model.ModelRequest) (*model.ModelResponse, error)
}

type PromptCacheRequester interface {
	PromptCacheCapabilities(modelID string) model.PromptCacheCapabilities
}

type StreamingRequester interface {
	StreamResponse(context.Context, model.ModelRequest, func(model.ModelStreamEvent) error) (*model.ModelResponse, error)
}

// CompactionRequester is an optional requester capability for standalone
// provider-side conversation compaction.
type CompactionRequester interface {
	CompactResponse(context.Context, model.ModelRequest) (*model.ModelResponse, error)
}

// PendingExternalWait describes a suspended tool call awaiting an external event,
// webhook, async job completion, or scheduled timer wakeup.
type PendingExternalWait struct {
	WaitID    string          `json:"wait_id"`
	CallID    string          `json:"call_id"`
	AgentID   string          `json:"agent_id,omitempty"`
	Tool      string          `json:"tool"`
	Kind      string          `json:"kind,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	ResumeAt  *time.Time      `json:"resume_at,omitempty"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	PauseTurn bool            `json:"pause_turn,omitempty"`
}

// ExternalWaitResponse is the durable continuation payload supplied when
// resuming a suspended external wait.
type ExternalWaitResponse struct {
	WaitID      string            `json:"wait_id"`
	Output      string            `json:"output,omitempty"`
	ModelOutput *model.ToolOutput `json:"model_output,omitempty"`
	Err         string            `json:"error,omitempty"`
}

type AgentOptions struct {
	MaxOutputTokens int64
	// A crash can separate a committed receipt from its batch checkpoint.
	SettledOutput              func(context.Context, model.OutputFunctionCall) (model.InputFunctionCallOutput, bool, error)
	LoadSteeringInputs         func(context.Context, string, bool) ([]SteeringInput, error)
	AcknowledgeSteeringInputs  func(context.Context, string, []SteeringInput) ([]SteeringInput, error)
	ID                         string
	Name                       string
	Logger                     *slog.Logger
	CacheWire                  *cachewire.Task
	ModelObserver              func(State, string, model.Failure)
	retry                      *retryTiming
	Profile                    string
	Provider                   string
	Protocol                   string
	ServerCompaction           bool
	LocalCompactionOnly        func(provider string) bool
	Media                      model.MediaSupport
	AttachmentLimits           modelruntime.AttachmentLimits
	Model                      string
	Execution                  ExecutionOptions
	DurableApproval            bool
	CustomInstructionProvider  bool
	ProjectInstructionsForTask func(context.Context, State) ([]ProjectInstruction, error)
	OnToolSkipped              func(context.Context, State, model.OutputFunctionCall, string)
	ProjectInstructionsForTool func(context.Context, State, model.OutputFunctionCall) ([]ProjectInstruction, error)
	// ToolVisible filters registered tools for each model request.
	ToolVisible           func(string) bool
	ToolVisibleForMode    func(string, string) bool
	ToolReadOnly          func(string) bool
	ToolConcurrencySafe   func(context.Context, model.OutputFunctionCall) bool
	CurrentPermissionMode func() string
	StreamObserverFor     func(State, model.ModelStreamEvent)
	StreamObserver        func(model.ModelStreamEvent)
	CompactionObserver    func(ContextCompactionEvent)
	Compactor             ContextCompactor
	ContextBuilder        RuntimeContextBuilder
	RetryPolicy           ModelRetryPolicy
	Tracer                observe.Tracer
	BeforeFinalizeHooks   []ext.BeforeFinalizeHook
	ContextContributors   []ext.ContextContributor
}

// SteeringInput is a durable user message that should join an active execution
// at its next model-request boundary.
type SteeringInput struct {
	QueueID     string              `json:"queue_id"`
	ExecutionID string              `json:"execution_id"`
	Input       model.ResponseInput `json:"input"`
}

// PendingToolApproval describes a suspended tool call awaiting host approval.
type PendingToolApproval struct {
	CallID                      string                `json:"call_id"`
	AgentID                     string                `json:"agent_id,omitempty"`
	Tool                        string                `json:"tool"`
	Arguments                   json.RawMessage       `json:"arguments,omitempty"`
	PathGrant                   *publictool.PathGrant `json:"path_grant,omitempty"`
	Reason                      string                `json:"reason,omitempty"`
	Fingerprint                 string                `json:"fingerprint,omitempty"`
	RequireExplicitConfirmation bool                  `json:"require_explicit_confirmation,omitempty"`
}

// ToolApprovalResponse is the durable continuation payload supplied when
// resuming a suspended tool approval wait.
type ToolApprovalResponse struct {
	Fingerprint string                      `json:"fingerprint,omitempty"`
	Decision    publictool.ApprovalDecision `json:"decision"`
}

type ContextCompactionEvent struct {
	Stage        string
	Mode         string
	Reason       string
	Strategy     string
	BeforeTokens int64
	AfterTokens  int64
	Threshold    int64
	Turns        int
	Error        error
}

// State is the resumable state for one agent task. Its clone and checkpoint
// codecs preserve typed and unknown multimodal input items.
type State struct {
	prefix         storage.ConversationPrefix
	transcriptBase storage.HistoryPrefix
	ModelFailure   *model.Failure `json:"model_failure,omitempty"`
	RunID          string         `json:"run_id,omitempty"`
	// InvocationScope follows copied receipts when a paused turn is forked.
	InvocationScope          string              `json:"invocation_scope"`
	ExecutionID              string              `json:"execution_id,omitempty"`
	AgentID                  string              `json:"agent_id,omitempty"`
	AgentName                string              `json:"agent_name,omitempty"`
	Provider                 string              `json:"provider,omitempty"`
	Protocol                 string              `json:"protocol,omitempty"`
	ServerCompaction         bool                `json:"server_compaction,omitempty"`
	Media                    model.MediaSupport  `json:"media,omitzero"`
	ServerCompactionFallback bool                `json:"server_compaction_fallback,omitempty"`
	ModelBinding             string              `json:"model_binding"`
	ModelContextKey          string              `json:"model_context_key"`
	ModelProfile             string              `json:"model_profile,omitempty"`
	Model                    string              `json:"model,omitempty"`
	ModelOverride            string              `json:"model_override,omitempty"`
	ReasoningEffort          string              `json:"reasoning_effort,omitempty"`
	FastMode                 bool                `json:"fast_mode,omitempty"`
	TaskSettingsVersion      int                 `json:"task_settings_version,omitempty"`
	Execution                ExecutionOptions    `json:"execution,omitempty"`
	PermissionOverride       string              `json:"permission_override,omitempty"`
	NoInteractiveDecisions   bool                `json:"no_interactive_decisions,omitempty"`
	AllowedTools             []string            `json:"allowed_tools,omitempty"`
	ResponseText             *model.ResponseText `json:"response_text,omitempty"`
	Goal                     string              `json:"goal,omitempty"`
	PersonalInstructions     string              `json:"personal_instructions,omitempty"`
	AppendOnlyTools          bool                `json:"append_only_tools,omitempty"`
	SelectedCategories       []string            `json:"selected_categories,omitempty"`
	SelectedTools            map[string][]string `json:"selected_tools,omitempty"`

	SeenCallIDs   map[string]bool `json:"seen_call_ids,omitempty"` // Execution-scoped, survives compaction.
	ReadStreak    readStreak      `json:"read_streak,omitzero"`
	VisibleTools  []string        `json:"visible_tools,omitempty"`
	ToolRounds    int             `json:"tool_rounds,omitempty"`
	MaxToolRounds int             `json:"max_tool_rounds,omitempty"`
	TaskError     string          `json:"task_error,omitempty"`
	FinalResponse *model.Response `json:"final_response,omitempty"`
	// Extensions stores opaque per-extension JSON state across execution checkpoints.
	Extensions map[string]json.RawMessage `json:"extensions,omitempty"`

	TaskInput             json.RawMessage `json:"task_input,omitempty"`
	PendingSteeringInputs []SteeringInput `json:"pending_steering_inputs,omitempty"`
	SteeringFinalizing    bool            `json:"pending_steering_finalizing,omitempty"`
	lune.Batch[model.OutputFunctionCall]
	Private             lune.PrivateState                     `json:"private,omitzero"`
	BufferedPrivate     map[int]lune.PrivateReceipt           `json:"buffered_private,omitempty"`
	PendingBatchOutputs map[int]model.InputFunctionCallOutput `json:"pending_batch_outputs,omitempty"`
	ApprovalState
	ExternalWaitState
	ContextState
}

type ApprovalState struct {
	PendingApproval  *PendingToolApproval        `json:"pending_approval,omitempty"`
	ApprovalDecision publictool.ApprovalDecision `json:"approval_decision,omitempty"`
}

type ExternalWaitState struct {
	PendingExternalWait *PendingExternalWait  `json:"pending_external_wait,omitempty"`
	ExternalWaitResult  *ExternalWaitResponse `json:"external_wait_result,omitempty"`
}

type ContextState struct {
	InputOverhead            int64                     `json:"input_overhead,omitempty"`
	Origins                  []storage.Origin          `json:"origins"`
	ProjectInstructionsReady bool                      `json:"project_instructions_ready,omitempty"`
	ProjectInstructions      []ProjectInstruction      `json:"project_instructions,omitempty"`
	ContextWindow            int64                     `json:"context_window,omitempty"`
	ReserveOutputTokens      int64                     `json:"reserve_output_tokens,omitempty"`
	AutoCompact              bool                      `json:"auto_compact,omitempty"`
	AutoCompactThreshold     float64                   `json:"auto_compact_threshold,omitempty"`
	LastInputTokens          int64                     `json:"last_input_tokens,omitempty"`
	OverflowCompactions      int                       `json:"overflow_compactions,omitempty"`
	History                  model.ResponseInput       `json:"history"`
	Transcript               model.ResponseInput       `json:"transcript,omitempty"`
	CompactionWarningEmitted bool                      `json:"compaction_warning_emitted,omitempty"`
	LastRequest              modelruntime.RequestTrace `json:"last_request,omitzero"`
	PromptCacheTurnState     string                    `json:"prompt_cache_turn_state,omitempty"`
	HostContext              string                    `json:"host_context,omitempty"`
	ContextAtTaskStart       bool                      `json:"context_at_task_start,omitempty"`
	ContextInsertIndex       int                       `json:"context_insert_index,omitempty"`
}

// TaskOptions configures one user task. A zero tool-round limit is unlimited.
type TaskOptions struct {
	Prefix          storage.ConversationPrefix
	Origins         []storage.Origin
	ModelBinding    string
	ModelContextKey string
	Conversation    ConversationState
	ExecutionID     string
	MaxToolRounds   int
	// Model optionally overrides the configured profile's model identifier for this task.
	Model                    string
	ReasoningEffort          string
	FastMode                 bool
	Goal                     string
	PersonalInstructions     string
	ProjectInstructionsReady bool
	ProjectInstructions      []ProjectInstruction
	ContextWindow            int64
	ReserveOutputTokens      int64
	AutoCompact              bool
	AutoCompactThreshold     float64
	Protocol                 string
	ServerCompaction         bool
	// LastInputTokens is the provider-reported input size of the session's latest
	// main request; it seeds the automatic compaction trigger so a measured
	// window usage above the threshold cannot be hidden by an under-estimate.
	LastInputTokens        int64
	Execution              ExecutionOptions
	PermissionOverride     string
	Extensions             map[string]json.RawMessage
	NoInteractiveDecisions bool
	ResponseText           *model.ResponseText
}

// ExecutionOptions contains the small set of controls that affect one Agent run.
// The host resolves defaults before constructing the agent.
type ExecutionOptions struct {
	// ModelMaxAttempts includes the first request; zero defaults to three, one disables retry.
	ModelMaxAttempts int           `json:"model_max_attempts,omitempty"`
	MaxSteps         int           `json:"max_steps,omitempty"`
	MaxConcurrency   int           `json:"max_concurrency,omitempty"`
	ModelTimeout     time.Duration `json:"model_timeout,omitempty"`
	ToolTimeout      time.Duration `json:"tool_timeout,omitempty"`
	TokenBudget      int64         `json:"token_budget,omitempty"`
}
