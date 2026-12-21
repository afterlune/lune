// Package tool exposes the extension contracts for host-provided tools and
// command execution backends.
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/afterlune/lune/core/model"
)

type PermissionClass string

const (
	PermissionSessionControl PermissionClass = "session-control"
	PermissionWorkspaceRead  PermissionClass = "workspace-read"
	PermissionWorkspaceWrite PermissionClass = "workspace-write"
	PermissionCommand        PermissionClass = "command"
	PermissionNetwork        PermissionClass = "network"
)

type Category struct {
	Name        string
	Description string
}

// Metadata classifies a tool for permission modes, plan-mode filtering, and
// whether it is exposed before category discovery.
type Metadata struct {
	Category        Category
	PermissionClass PermissionClass
	ReadOnly        bool
	// AlwaysVisible exposes the tool alongside the category selector. Permission
	// and Plan mode checks still determine whether it is available.
	AlwaysVisible bool
	// Timeout caps a single invocation of this tool; zero uses the graph node's ToolTimeout.
	Timeout time.Duration
}

func (m Metadata) Valid() bool {
	switch m.PermissionClass {
	case PermissionSessionControl, PermissionWorkspaceRead, PermissionWorkspaceWrite, PermissionCommand, PermissionNetwork:
		return true
	default:
		return false
	}
}

// Definition describes a tool to a model provider.
type Definition = model.FunctionTool

// Tool runs one model-requested operation. Its Definition is snapshotted when
// registered and must remain stable; build a new Registry to change it. The
// invocation ID is available via InvocationID(ctx); IdempotencyKey(ctx) stays
// stable across recovery retries while AttemptID(ctx) is distinct per attempt.
// The same instance may run concurrently across sessions and should return
// promptly when ctx is canceled.
type Tool interface {
	Definition() Definition
	Run(context.Context, json.RawMessage) Result
}

// IdempotentTool optionally declares that a non-read-only tool can safely use
// IdempotencyKey(ctx) to deduplicate a recovery attempt with a distinct
// AttemptID(ctx). Implementations must enforce that key at the side-effect
// boundary and fail closed when they cannot establish whether an earlier
// attempt took effect.
type IdempotentTool interface {
	SupportsIdempotentRetry(context.Context, json.RawMessage) bool
}

// ConcurrencySafeTool optionally declares whether a single invocation with the
// supplied JSON arguments is safe to execute concurrently with sibling
// parallel-safe calls in the same model turn. Implementations must be pure,
// synchronous, and fail-closed (returning false on invalid or ambiguous args).
type ConcurrencySafeTool interface {
	IsConcurrencySafe(context.Context, json.RawMessage) bool
}

type Registration struct {
	Tool     Tool
	Metadata Metadata
}

type Result struct {
	Details        *ExecutionDetails
	Output         string
	ModelOutput    *model.ToolOutput
	TranscriptOnly []model.ContentPart
	Err            error
}

// OutputObserver receives one callback when a tool shortens its model-visible
// output. Hosts use it to count truncations without parsing tool results.
type OutputObserver func(originalBytes int)

type outputObserverKey struct{}

func WithOutputObserver(ctx context.Context, observer OutputObserver) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, outputObserverKey{}, observer)
}

// NotifyOutputTruncated reports that a tool trimmed its output before the
// result reached the model.
func NotifyOutputTruncated(ctx context.Context, originalBytes int) {
	if ctx == nil {
		return
	}
	if observer, ok := ctx.Value(outputObserverKey{}).(OutputObserver); ok && observer != nil {
		observer(originalBytes)
	}
}

func (r Result) Text() string {
	if r.Err == nil {
		return r.Output
	}
	if strings.TrimSpace(r.Output) == "" {
		return "Error: " + r.Err.Error()
	}
	return r.Output + "\nError: " + r.Err.Error()
}

type CallIdentity struct {
	SessionID      string
	TaskID         string
	RunID          string
	ExecutionID    string
	AgentID        string
	InvocationID   string
	AttemptID      string
	IdempotencyKey string
}

type callIdentityKey struct{}

func WithCallIdentity(ctx context.Context, identity CallIdentity) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, callIdentityKey{}, identity)
}

func CallIdentityFromContext(ctx context.Context) CallIdentity {
	if ctx == nil {
		return CallIdentity{}
	}
	identity, _ := ctx.Value(callIdentityKey{}).(CallIdentity)
	return identity
}

func WithInvocationID(ctx context.Context, id string) context.Context {
	if ctx == nil || id == "" {
		return ctx
	}
	identity := CallIdentityFromContext(ctx)
	identity.InvocationID = id
	return WithCallIdentity(ctx, identity)
}

func InvocationID(ctx context.Context) string {
	return CallIdentityFromContext(ctx).InvocationID
}

// AttemptID returns the per-attempt identity assigned for the current tool execution.
func AttemptID(ctx context.Context) string {
	return CallIdentityFromContext(ctx).AttemptID
}

// IdempotencyKey returns the stable deduplication key shared across recovery retries.
func IdempotencyKey(ctx context.Context) string {
	return CallIdentityFromContext(ctx).IdempotencyKey
}

type CommandRequest struct {
	// OnOutput receives transient stdout/stderr bytes during Execute only.
	// Implementations must stop on errors and finish callbacks before returning.
	OnOutput     func([]byte) error `json:"-"`
	Command      string
	Workspace    string
	InvocationID string
	// Background keeps the command alive after its agent task ends. The host
	// still owns it and stops it when the session or Core closes.
	Background bool `json:"background,omitempty"`
	Sandbox    SandboxPolicy
}

// PathAccess describes one path scope explicitly approved for a plan.
type PathAccess string

const (
	PathRead      PathAccess = "read"
	PathReadWrite PathAccess = "read_write"
)

// PathGrant adds an absolute directory to a permission snapshot. The snapshot
// owner determines whether the grant is session-wide or plan-scoped.
type PathGrant struct {
	Path   string     `json:"path"`
	Access PathAccess `json:"access"`
}

// ApprovalDecision represents the user's explicit decision for a permission request.
type ApprovalDecision string

const (
	ApprovalAllowOnce    ApprovalDecision = "allow_once"
	ApprovalAllowSession ApprovalDecision = "allow_session"
	ApprovalDeny         ApprovalDecision = "deny"
)

// SessionApproval records an approved tool operation for the lifetime of a session.
type SessionApproval struct {
	Tool        string `json:"tool"`
	Arguments   string `json:"arguments,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// PlanAuthorization records the host-approved capabilities for one plan run.
// Paths and high-risk commands are exact grants; an empty value grants nothing.
type PlanAuthorization struct {
	Paths                    []PathGrant `json:"paths,omitempty"`
	AllowNetwork             bool        `json:"allow_network,omitempty"`
	AllowedTools             []string    `json:"allowed_tools,omitempty"`
	ApprovedHighRiskCommands []string    `json:"approved_high_risk_commands,omitempty"`
}

// SandboxPolicy is passed to command executors for every invocation. The
// built-in executor enforces this policy with the operating system sandbox.
type SandboxPolicy struct {
	PermissionMode string      `json:"permission_mode"`
	Workspace      string      `json:"workspace"`
	HomeDir        string      `json:"home_dir,omitempty"`
	Grants         []PathGrant `json:"grants,omitempty"`
	// CommandToolchainPaths are host-authorized directories added to the child
	// command search path. They remain read and execute only under the sandbox.
	CommandToolchainPaths []string `json:"command_toolchain_paths,omitempty"`
	// ProtectedPaths are protected git metadata, configuration, and state paths
	// mounted read-only inside sandboxes that support subpath enforcement.
	ProtectedPaths []string `json:"protected_paths,omitempty"`
	// DeniedReadPaths are host credential paths masked or denied inside
	// Plan / read-only command sandboxes.
	DeniedReadPaths    []string `json:"denied_read_paths,omitempty"`
	Network            bool     `json:"network,omitempty"`
	IsolateHostRuntime bool     `json:"isolate_host_runtime,omitempty"`
	TempDir            string   `json:"temp_dir,omitempty"`
	// CacheDir is a host-selected, workspace-scoped persistent cache directory.
	// The Linux sandbox grants write access only to this directory.
	CacheDir string `json:"cache_dir,omitempty"`
	// ReadOnlyWorkspace mounts the workspace read-only for callers that request
	// a read-only sandbox so kernel policy refuses workspace writes.
	ReadOnlyWorkspace bool `json:"read_only_workspace,omitempty"`
	HostReadOnly      bool `json:"host_read_only,omitempty"`
}

type planAuthorizationContextKey struct{}

type planReadOnlyShellContextKey struct{}

// WithPlanReadOnlyShell marks a command context whose shell must run
// read-only: the workspace is not writable and outbound network is cut.
// Executors use it to fill SandboxPolicy so the restriction is enforced by OS
// sandbox policy when supported.
func WithPlanReadOnlyShell(ctx context.Context, enabled bool) context.Context {
	if ctx == nil || !enabled {
		return ctx
	}
	return context.WithValue(ctx, planReadOnlyShellContextKey{}, true)
}

// PlanReadOnlyShell reports whether the context requests a read-only shell.
func PlanReadOnlyShell(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(planReadOnlyShellContextKey{}).(bool)
	return enabled
}

type noInteractiveDecisionsContextKey struct{}

// WithPlanAuthorization scopes pre-approved plan capabilities to a task.
func WithPlanAuthorization(ctx context.Context, authorization PlanAuthorization) context.Context {
	if ctx == nil {
		return nil
	}
	copy := authorization
	copy.Paths = append([]PathGrant(nil), authorization.Paths...)
	copy.AllowedTools = append([]string(nil), authorization.AllowedTools...)
	copy.ApprovedHighRiskCommands = append([]string(nil), authorization.ApprovedHighRiskCommands...)
	return context.WithValue(ctx, planAuthorizationContextKey{}, copy)
}

// PlanAuthorizationFromContext returns the capabilities approved for this task.
func PlanAuthorizationFromContext(ctx context.Context) PlanAuthorization {
	if ctx == nil {
		return PlanAuthorization{}
	}
	authorization, _ := ctx.Value(planAuthorizationContextKey{}).(PlanAuthorization)
	return authorization
}

// WithNoInteractiveDecisions prevents approval and question callbacks after a
// plan has started. Unapproved operations are reported as blockers.
func WithNoInteractiveDecisions(ctx context.Context, disabled bool) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, noInteractiveDecisionsContextKey{}, disabled)
}

func NoInteractiveDecisions(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	disabled, _ := ctx.Value(noInteractiveDecisionsContextKey{}).(bool)
	return disabled
}

type CommandResult struct {
	ExitCode *int
	Output   string
}

// CommandExecutor executes a shell command. The built-in executor enforces
// CommandRequest.Sandbox with the OS. A host override is trusted and must
// enforce the supplied policy itself. Implementations must support concurrent
// calls from separate sessions and should return promptly when ctx is canceled.
type CommandExecutor interface {
	Execute(context.Context, CommandRequest) (CommandResult, error)
}

var ErrInvalidTool = errors.New("invalid tool registration")

// ExecutionBlockerError means a task needs a permission decision that was not
// included in its approved plan. Hosts should report the blocker and ask the
// user to re-plan instead of opening an execution-time approval prompt.
type ExecutionBlockerError struct {
	Tool   string
	Reason string
}

func (e *ExecutionBlockerError) Error() string {
	if e == nil {
		return "execution is blocked by an unapproved action"
	}
	if e.Reason == "" {
		return "execution is blocked by an unapproved action: " + e.Tool
	}
	return e.Reason
}

// SuspendError lets a tool durably pause the owning agent until the host
// completes the wait via Core.CompleteExternalWait (or SessionRuntime.CompleteExternalWait).
// Tools that perform external side effects before returning SuspendError must set
// Metadata.ReadOnly = false so they are never batched in parallel.
type SuspendError struct {
	WaitID   string          `json:"wait_id,omitempty"`
	Kind     string          `json:"kind,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	ResumeAt *time.Time      `json:"resume_at,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
	// PauseTurn yields WaitTurn immediately with TaskPaused, for human-in-the-loop waits.
	PauseTurn bool `json:"pause_turn,omitempty"`
}

func (e *SuspendError) Error() string {
	if e == nil {
		return "tool execution suspended awaiting external completion"
	}
	if e.Reason != "" {
		return e.Reason
	}
	if e.Kind != "" {
		return "tool execution suspended awaiting " + e.Kind
	}
	return "tool execution suspended awaiting external completion"
}
