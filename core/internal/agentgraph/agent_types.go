package agentgraph

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/afterlune/lune/core/ext"
	"github.com/afterlune/lune/core/internal/cachewire"
	"github.com/afterlune/lune/core/internal/model"
	publicmodel "github.com/afterlune/lune/core/model"
	"github.com/afterlune/lune/core/observe"
	publictool "github.com/afterlune/lune/core/tool"
)

const UserQuestionContinuation = "user_question"
const ToolApprovalContinuation = "tool_approval"
const ModelRecoveryContinuation = "model_recovery"
const CommandCompletionBlocker = "running_commands"
const ExecutionBlockerContinuation = "execution_blocker"
const TokenBudgetContinuation = "token_budget"
const SubagentDispatchContinuation = "subagent_dispatch"
const ExternalWaitContinuation = "external_wait"

// CurrentTaskSettingsVersion identifies the task-settings snapshot stored in checkpoints.
const CurrentTaskSettingsVersion = 13

const (
	TeamDispatchTask = "task"
	TeamDispatchFork = "fork"

	// DefaultMaxTeamChildrenPerAgent disables delegation until a positive limit is configured.
	DefaultMaxTeamChildrenPerAgent = 0
	// DefaultMaxTeamDepth counts root as depth zero, allowing children and grandchildren.
	DefaultMaxTeamDepth = 2
)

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

type TeamAssignment struct {
	ID    string `json:"id"`
	Model string `json:"model"`
	Task  string `json:"task"`
}

type TeamMemberResult struct {
	ID          string `json:"id"`
	Model       string `json:"model,omitempty"`
	Provider    string `json:"provider,omitempty"`
	ContextMode string `json:"context_mode,omitempty"`
	Text        string `json:"text,omitempty"`
	Error       string `json:"error,omitempty"`
}

// PendingSubagentDispatch describes a suspended dispatch_team wait awaiting
// external or remote subagent completion.
type PendingSubagentDispatch struct {
	DispatchID       string           `json:"dispatch_id"`
	CallID           string           `json:"call_id"`
	ParentAgentID    string           `json:"parent_agent_id"`
	DispatchMode     string           `json:"dispatch_mode,omitempty"`
	MinimumSuccesses int              `json:"minimum_successes,omitempty"`
	Assignments      []TeamAssignment `json:"assignments"`
	BranchModes      []string         `json:"branch_modes,omitempty"`
	Depth            int              `json:"depth"`
	MaxDepth         int              `json:"max_depth"`
	PermissionMode   string           `json:"permission_mode,omitempty"`
	PlanMode         bool             `json:"plan_mode,omitempty"`
}

// SubagentDispatchResponse is the durable continuation payload supplied when
// resuming a suspended subagent dispatch wait.
type SubagentDispatchResponse struct {
	DispatchID string             `json:"dispatch_id"`
	Results    []TeamMemberResult `json:"results"`
}

// PendingExternalWait describes a suspended tool call awaiting an external event,
// webhook, async job completion, or scheduled timer wakeup.
type PendingExternalWait struct {
	WaitID   string          `json:"wait_id"`
	CallID   string          `json:"call_id"`
	AgentID  string          `json:"agent_id,omitempty"`
	Tool     string          `json:"tool"`
	Kind     string          `json:"kind,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	ResumeAt *time.Time      `json:"resume_at,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// ExternalWaitResponse is the durable continuation payload supplied when
// resuming a suspended external wait.
type ExternalWaitResponse struct {
	WaitID      string            `json:"wait_id"`
	Output      string            `json:"output,omitempty"`
	ModelOutput *model.ToolOutput `json:"model_output,omitempty"`
	Err         string            `json:"error,omitempty"`
}

// AsyncTeamDispatcher may be implemented by TeamExecutor to offload subagent
// branches asynchronously via SubagentDispatchContinuation instead of running
// in-process luneGraph branches.
type AsyncTeamDispatcher interface {
	DispatchAsync(ctx context.Context, parent State, dispatch PendingSubagentDispatch, branches []State) (bool, error)
}

type teamCacheIdentity struct {
	Provider string `json:"provider,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Model    string `json:"model,omitempty"`
	Key      string `json:"key,omitempty"`
}

type TeamExecutor interface {
	Profiles() map[string]model.ModelProfile
	MaxParallelAgents() int
	PrepareBranch(context.Context, State, TeamAssignment, TaskOptions) (State, error)
	Requester(context.Context, State) (Requester, error)
}

type AgentOptions struct {
	LoadSteeringInputs         func(context.Context, string, bool) ([]SteeringInput, error)
	AcknowledgeSteeringInputs  func(context.Context, string, []SteeringInput) ([]SteeringInput, error)
	ActiveCommands             func(State) bool
	StopCommands               func(State) error
	ID                         string
	Name                       string
	Logger                     *slog.Logger
	CacheWire                  *cachewire.History
	ModelObserver              func(State, string, publicmodel.Failure)
	retry                      *retryTiming
	Profile                    string
	Provider                   string
	Protocol                   string
	ServerCompaction           bool
	LocalCompactionOnly        func(provider string) bool
	SupportsInputAudio         bool
	Model                      string
	Execution                  ExecutionOptions
	Team                       TeamExecutor
	AskUser                    bool
	DurableApproval            bool
	CustomInstructionProvider  bool
	ProjectInstructionsForTask func(context.Context, State) ([]ProjectInstruction, error)
	GoalForTask                func(context.Context, State) (string, error)
	ProjectInstructionsForTool func(context.Context, State, model.OutputFunctionCall) ([]ProjectInstruction, error)
	BlockerObserver            func(context.Context, State, string, string)
	// ToolVisible filters registered tools for each model request.
	ToolVisible           func(string) bool
	ToolVisibleForMode    func(string, string) bool
	ToolReadOnly          func(string) bool
	ToolConcurrencySafe   func(context.Context, model.OutputFunctionCall) bool
	CurrentPermissionMode func() string
	StreamObserverFor     func(State, model.ModelStreamEvent)
	OnBranchStarted       func(context.Context, State)
	OnBranchFinished      func(context.Context, State, error)
	StreamObserver        func(model.ModelStreamEvent)
	CompactionObserver    func(ContextCompactionEvent)
	Compactor             ContextCompactor
	ContextBuilder        RuntimeContextBuilder
	RetryPolicy           ModelRetryPolicy
	Tracer                observe.Tracer
	BeforeFinalizeHooks   []ext.BeforeFinalizeHook
	ContextContributors   []ext.ContextContributor
	GraphExtensions       []ext.GraphExtension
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
	Decision publictool.ApprovalDecision `json:"decision"`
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
	Subagent                SubagentModel        `json:"subagent_model,omitzero"`
	CommandFinalizeAttempts int                  `json:"command_finalize_attempts,omitempty"`
	ModelFailure            *publicmodel.Failure `json:"model_failure,omitempty"`
	RunID                   string               `json:"run_id,omitempty"`
	// ExecutionID is stable across resume attempts and namespaces tool calls.
	ExecutionID              string                       `json:"execution_id,omitempty"`
	AgentID                  string                       `json:"agent_id,omitempty"`
	AgentName                string                       `json:"agent_name,omitempty"`
	Provider                 string                       `json:"provider,omitempty"`
	Protocol                 string                       `json:"protocol,omitempty"`
	ServerCompaction         bool                         `json:"server_compaction,omitempty"`
	SupportsInputAudio       bool                         `json:"supports_input_audio"`
	ServerCompactionFallback bool                         `json:"server_compaction_fallback,omitempty"`
	ModelProfile             string                       `json:"model_profile,omitempty"`
	Model                    string                       `json:"model,omitempty"`
	ModelOverride            string                       `json:"model_override,omitempty"`
	ReasoningEffort          string                       `json:"reasoning_effort,omitempty"`
	FastMode                 bool                         `json:"fast_mode,omitempty"`
	TaskSettingsVersion      int                          `json:"task_settings_version,omitempty"`
	Execution                ExecutionOptions             `json:"execution,omitempty"`
	PermissionOverride       string                       `json:"permission_override,omitempty"`
	PlanMode                 bool                         `json:"plan_mode,omitempty"`
	PlanAuthorization        publictool.PlanAuthorization `json:"plan_authorization,omitempty"`
	NoInteractiveDecisions   bool                         `json:"no_interactive_decisions,omitempty"`
	AllowedTools             []string                     `json:"allowed_tools,omitempty"`
	ResponseText             *model.ResponseText          `json:"response_text,omitempty"`
	BlockerID                string                       `json:"blocker_id,omitempty"`
	BlockerTool              string                       `json:"blocker_tool,omitempty"`
	BlockerReason            string                       `json:"blocker_reason,omitempty"`
	Goal                     string                       `json:"goal,omitempty"`
	GoalID                   string                       `json:"goal_id,omitempty"`
	GoalRevision             int64                        `json:"goal_revision,omitempty"`
	AutomaticGoal            bool                         `json:"automatic_goal,omitempty"`
	PersonalInstructions     string                       `json:"personal_instructions,omitempty"`
	ProjectInstructionsReady bool                         `json:"project_instructions_ready,omitempty"`
	ProjectInstructions      []ProjectInstruction         `json:"project_instructions,omitempty"`
	ContextWindow            int64                        `json:"context_window,omitempty"`
	ReserveOutputTokens      int64                        `json:"reserve_output_tokens,omitempty"`
	AutoCompact              bool                         `json:"auto_compact,omitempty"`
	AutoCompactThreshold     float64                      `json:"auto_compact_threshold,omitempty"`
	LastInputTokens          int64                        `json:"last_input_tokens,omitempty"`
	OverflowCompactions      int                          `json:"overflow_compactions,omitempty"`
	History                  model.ResponseInput          `json:"history"`
	Transcript               model.ResponseInput          `json:"transcript,omitempty"`
	CompactionWarningEmitted bool                         `json:"compaction_warning_emitted,omitempty"`
	LastRequest              model.RequestTrace           `json:"last_request,omitzero"`
	PromptCacheTurnState     string                       `json:"prompt_cache_turn_state,omitempty"`
	AppendOnlyTools          bool                         `json:"append_only_tools,omitempty"`
	HostContext              string                       `json:"host_context,omitempty"`
	ContextAtTaskStart       bool                         `json:"context_at_task_start,omitempty"`
	ContextInsertIndex       int                          `json:"context_insert_index,omitempty"`
	SelectedCategories       []string                     `json:"selected_categories,omitempty"`
	SelectedTools            map[string][]string          `json:"selected_tools,omitempty"`
	PendingApproval          *PendingToolApproval         `json:"pending_approval,omitempty"`
	ApprovalDecision         publictool.ApprovalDecision  `json:"approval_decision,omitempty"`
	ApprovalDecisionReady    bool                         `json:"approval_decision_ready,omitempty"`
	RoundInvocationIDs       bool                                  `json:"round_invocation_ids,omitempty"`
	PendingCalls             []model.OutputFunctionCall            `json:"pending_calls,omitempty"`
	PendingIndex             int                                   `json:"pending_index,omitempty"`
	ReadStreak               readStreak                            `json:"read_streak,omitzero"`
	PendingBatchOutputs      map[int]model.InputFunctionCallOutput `json:"pending_batch_outputs,omitempty"`
	VisibleTools             []string                              `json:"visible_tools,omitempty"`
	ToolRounds               int                          `json:"tool_rounds,omitempty"`
	MaxToolRounds            int                          `json:"max_tool_rounds,omitempty"`
	TaskError                string                       `json:"task_error,omitempty"`
	FinalResponse            *model.Response              `json:"final_response,omitempty"`
	TeamBranch               bool                         `json:"team_branch,omitempty"`
	TeamTaskID               string                       `json:"team_task_id,omitempty"`
	TeamTask                 string                       `json:"team_task,omitempty"`
	TeamModel                string                       `json:"team_model,omitempty"`
	TeamProvider             string                       `json:"team_provider,omitempty"`
	TeamText                 string                       `json:"team_text,omitempty"`
	TeamError                string                       `json:"team_error,omitempty"`
	TeamStarted              bool                         `json:"team_started,omitempty"`
	TeamRunID                string                       `json:"team_run_id,omitempty"`
	TeamDispatchID           string                       `json:"team_dispatch_id,omitempty"`
	TeamAssignments          []TeamAssignment             `json:"team_assignments,omitempty"`
	TeamMinimumSuccesses     int                          `json:"team_minimum_successes,omitempty"`
	TeamDispatchMode         string                       `json:"team_dispatch_mode,omitempty"`
	TeamBranchModes          []string                     `json:"team_branch_modes,omitempty"`
	TeamForkBaseInput        *model.ResponseInput         `json:"team_fork_base_input,omitempty"`
	TeamForkBaseCache        teamCacheIdentity            `json:"team_fork_base_cache,omitzero"`
	TeamForkSourceCache      teamCacheIdentity            `json:"team_fork_source_cache,omitzero"`
	TeamForked               bool                         `json:"team_forked,omitempty"`
	TeamForkPrefixItems      int                          `json:"team_fork_prefix_items,omitempty"`
	TeamDepth                int                          `json:"team_depth,omitempty"`
	TeamChildrenCreated      int                          `json:"team_children_created,omitempty"`
	UserQuestions            []model.UserQuestionItem     `json:"user_questions,omitempty"`
	UserAnswers              []model.UserQuestionResponse `json:"user_answers,omitempty"`
	UserAnswerReady          bool                         `json:"user_answer_ready,omitempty"`
	// Extensions stores opaque per-extension JSON state across graph checkpoints.
	Extensions               map[string]json.RawMessage   `json:"extensions,omitempty"`
	PendingSubagentDispatch  *PendingSubagentDispatch     `json:"pending_subagent_dispatch,omitempty"`
	SubagentDispatchResults  []TeamMemberResult           `json:"subagent_dispatch_results,omitempty"`
	SubagentDispatchReady    bool                         `json:"subagent_dispatch_ready,omitempty"`
	PendingExternalWait      *PendingExternalWait         `json:"pending_external_wait,omitempty"`
	ExternalWaitResult       *ExternalWaitResponse        `json:"external_wait_result,omitempty"`
	ExternalWaitReady        bool                         `json:"external_wait_ready,omitempty"`
	TaskInput                json.RawMessage              `json:"task_input,omitempty"`
	PendingSteeringInputs    []SteeringInput              `json:"pending_steering_inputs,omitempty"`
	SteeringFinalizing       bool                         `json:"pending_steering_finalizing,omitempty"`
}

// TaskOptions configures one user task. A zero tool-round limit is unlimited.
// SubagentModel pins the delegation policy to a task, including after recovery.
type SubagentModel struct {
	Profile              string  `json:"profile"`
	Effort               string  `json:"effort,omitempty"`
	Provider             string  `json:"provider"`
	Model                string  `json:"model"`
	ContextWindow        int64   `json:"context_window,omitempty"`
	ReserveOutputTokens  int64   `json:"reserve_output_tokens,omitempty"`
	AutoCompact          bool    `json:"auto_compact,omitempty"`
	AutoCompactThreshold float64 `json:"auto_compact_threshold,omitempty"`
}

type TaskOptions struct {
	Subagent      SubagentModel
	Conversation  ConversationState
	ExecutionID   string
	MaxToolRounds int
	// Model optionally overrides the configured profile's model identifier for this task.
	Model                    string
	ReasoningEffort          string
	FastMode                 bool
	Goal                     string
	GoalID                   string
	GoalRevision             int64
	AutomaticGoal            bool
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
	PlanMode               bool
	PlanAuthorization      publictool.PlanAuthorization
	NoInteractiveDecisions bool
	ResponseText           *model.ResponseText
}

// ExecutionOptions contains the small set of controls that affect one Agent run.
// Zero team limits inherit host defaults or use the built-in defaults.
type ExecutionOptions struct {
	// ModelMaxAttempts includes the first request; zero defaults to three, one disables retry.
	ModelMaxAttempts int           `json:"model_max_attempts,omitempty"`
	MaxSteps         int           `json:"max_steps,omitempty"`
	MaxInvocations   int           `json:"max_invocations,omitempty"`
	MaxConcurrency   int           `json:"max_concurrency,omitempty"`
	ModelTimeout     time.Duration `json:"model_timeout,omitempty"`
	ToolTimeout      time.Duration `json:"tool_timeout,omitempty"`
	JoinTimeout      time.Duration `json:"join_timeout,omitempty"`
	TeamEntryTimeout time.Duration `json:"team_entry_timeout,omitempty"`
	TeamQuorum       int           `json:"team_quorum,omitempty"`
	// MaxTeamChildrenPerAgent caps cumulative direct children dispatched by one agent.
	MaxTeamChildrenPerAgent int `json:"max_team_children_per_agent,omitempty"`
	// MaxTeamDepth counts the root agent as depth zero.
	MaxTeamDepth int   `json:"max_team_depth,omitempty"`
	TokenBudget  int64 `json:"token_budget,omitempty"`
}
