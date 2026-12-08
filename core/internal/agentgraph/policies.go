package agentgraph

import (
	"context"
	"encoding/json"
	"time"

	publicmodel "github.com/afterlune/lune/core/model"
)

// ContextCompactionRequest supplies the request state and summarization helper
// to a custom ContextCompactor.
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

// ContextCompactor customizes context compaction when configured on AgentOptions
// or Core Config.
type ContextCompactor interface {
	Compact(ctx context.Context, req ContextCompactionRequest) (CompactionResult, error)
}

// ContextCompactionTrigger is an optional capability on ContextCompactor that
// overrides the default token-threshold check for automatic compaction.
type ContextCompactionTrigger interface {
	ShouldCompact(req ContextCompactionRequest) bool
}

// InstructionLoadRequest describes when workspace or task instructions are loaded.
type InstructionLoadRequest struct {
	SessionID   string
	ExecutionID string
	AgentID     string
	TeamBranch  bool
	ToolName    string
	ToolArgs    json.RawMessage
	Existing    []ProjectInstruction
}

// InstructionProvider replaces the default AGENTS.md discovery when configured.
type InstructionProvider interface {
	LoadInstructions(ctx context.Context, req InstructionLoadRequest) ([]ProjectInstruction, error)
}

// RuntimeContextInput describes the task and host inputs used to assemble the
// model system prompt and runtime context message.
type RuntimeContextInput struct {
	SessionID              string
	ExecutionID            string
	AgentID                string
	TeamBranch             bool
	TeamDepth              int
	MaxTeamChildren        int
	MaxTeamDepth           int
	PermissionMode         string
	PlanMode               bool
	TeamEnabled            bool
	NoInteractiveDecisions bool
	Goal                   string
	PersonalInstructions   string
	ProjectInstructions    []ProjectInstruction
	VisibleTools           []string
	DefaultSystemPrompt    string
	DefaultRuntimeContext  string
}

// RuntimeContextOutput replaces the system prompt and/or runtime context when
// non-empty. Empty fields fall back to DefaultSystemPrompt / DefaultRuntimeContext.
type RuntimeContextOutput struct {
	SystemPrompt   string
	RuntimeContext string
}

// RuntimeContextBuilder customizes system prompt and runtime context assembly.
type RuntimeContextBuilder interface {
	BuildContext(ctx context.Context, input RuntimeContextInput) (RuntimeContextOutput, error)
}

// ModelRetryAction determines how a failed model attempt should proceed.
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
	TeamBranch      bool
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

// ModelRetryPolicy customizes error classification, backoff, retry, and recovery
// pause behavior for model requests.
type ModelRetryPolicy interface {
	EvaluateRetry(ctx context.Context, input ModelRetryInput) ModelRetryDecision
}
