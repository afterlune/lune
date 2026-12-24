package ext

import (
	"context"
	"encoding/json"
	"time"
)

// FinalizeAction selects how the microkernel handles a model response that
// contains no tool calls.
type FinalizeAction uint8

const (
	// FinalizeAccept allows the turn to finish normally.
	FinalizeAccept FinalizeAction = iota
	// FinalizeInjectMessage appends DeveloperMessage to history and continues the loop.
	FinalizeInjectMessage
	// FinalizeSuspend pauses the execution via the generic external_wait continuation.
	FinalizeSuspend
)

// FinalizeInput describes a candidate final answer presented to BeforeFinalizeHook.
type FinalizeInput struct {
	SessionID   string
	RunID       string
	ExecutionID string
	AgentID     string
	// State is the extension-owned JSON state map for the current execution.
	State map[string]json.RawMessage
}

// FinalizeDecision is returned by BeforeFinalizeHook.
type FinalizeDecision struct {
	Action           FinalizeAction
	DeveloperMessage string
	WaitID           string
	WaitKind         string
	WaitReason       string
	WaitResumeAt     *time.Time
	WaitMetadata     json.RawMessage
	// StateUpdates merges updated extension-owned JSON entries back into State.
	StateUpdates map[string]json.RawMessage
}

// BeforeFinalizeHook runs when the model returns a final answer with no tool calls.
// Returning FinalizeInjectMessage appends a developer message and continues the loop;
// returning FinalizeSuspend pauses via external_wait.
type BeforeFinalizeHook interface {
	BeforeFinalize(ctx context.Context, input FinalizeInput) (FinalizeDecision, error)
}

// TurnScope owns session-bound state in one extension namespace. Check runs
// before starting work or accepting a reply. On fork, CheckFork may reject
// an owned turn. Otherwise the binding is removed from the copy.
// Both checks must be read-only and must not call back into the host.
type TurnScope struct {
	Key       string
	Check     func(context.Context, string, json.RawMessage) error
	CheckFork func(json.RawMessage) error
}

// AttemptHook acquires resources for one run or resume. Each returned release
// runs in reverse order before the queue commits, even on setup failure.
type AttemptHook func(ctx context.Context, executionID string) (release func(context.Context) error, err error)

// TurnEventKind identifies one durable turn lifecycle notification.
type TurnEventKind string

const (
	TurnStarted  TurnEventKind = "started"
	TurnFinished TurnEventKind = "finished"
	TurnPaused   TurnEventKind = "paused"
	TurnUsage    TurnEventKind = "usage"
)

// TurnLifecycleEvent reports turn lifecycle and token usage to TurnObserver.
// Observers must not hold internal locks while waiting on synchronous turns.
type TurnLifecycleEvent struct {
	Kind         TurnEventKind
	SessionID    string
	ExecutionID  string
	Status       string
	RequestKey   string
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
	DurationMs   int64
	Metadata     json.RawMessage
}

// TurnObserver observes a started attempt or a committed pause or terminal
// result. Notification is not a durable delivery mechanism. Use the stored
// event stream to recover missed events.
type TurnObserver interface {
	OnTurnEvent(ctx context.Context, event TurnLifecycleEvent)
}

// ContextRequest carries metadata for ContextContributor to build stable prompt
// and developer context sections without overwriting other extensions.
type ContextRequest struct {
	SessionID      string
	ExecutionID    string
	AgentID        string
	PermissionMode string
	VisibleTools   []string
	// ToolOwners contains implementation labels for visible tools, never authorization.
	ToolOwners map[string]string
	State      map[string]json.RawMessage
}

// ContextContribution supplies optional prompt fragments from one extension.
// Sections are merged in deterministic registration order to preserve prompt caching.
type ContextContribution struct {
	SystemPromptSection string
	RuntimeSection      string
	GuidanceSection     string
	StateUpdates        map[string]json.RawMessage
}

// ContextContributor contributes byte-stable system prompt and developer context
// sections without overwriting other extensions.
type ContextContributor interface {
	Name() string
	ContributeContext(ctx context.Context, req ContextRequest) (ContextContribution, error)
}
