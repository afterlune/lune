// Package tool exposes the extension contracts for host-provided tools and
// command execution backends.
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/afterlune/lune"
	"github.com/afterlune/lune/app/internal/host/model"
)

// ErrOutcomeUnknown reports a dispatched effect without a reliable outcome.
// Durable hosts must reconcile it before allowing execution to continue.
var ErrOutcomeUnknown = errors.New("tool outcome unknown")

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

// Metadata classifies a tool for permission modes,
// whether it is exposed before category discovery.
type Metadata struct {
	Category        Category
	PermissionClass PermissionClass
	// ReadOnly permits concurrency and retry after an unknown outcome.
	// For custom classes it also requires the provider's read-only declaration.
	ReadOnly bool
	// Delegates yields the concurrency slot while waiting for a child. A tool
	// using Core.RunChildTask may be re-entered to collect the same execution
	// after recovery. Keep all side effects inside the managed child.
	Delegates bool
	// AlwaysVisible exposes the tool alongside the category selector. Permission
	// checks still determine whether it is available.
	AlwaysVisible bool
	// SuppressRepeatReadHint opts a read-only tool out of repeated-read hints
	// (for example, a long-polling status reader).
	SuppressRepeatReadHint bool
	// Timeout caps a single invocation of this tool; zero uses the step's ToolTimeout.
	Timeout time.Duration
}

// Builtin reports whether the class has built-in permission semantics.
// A host can declare other classes through its permission provider.
func (c PermissionClass) Builtin() bool {
	switch c {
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
	// Owner identifies the implementation for context contributors, approvals
	// and recovery. Dynamic registrations default to their group source.
	// Supply a stable owner across restarts and change it when replacing a
	// device, or implement FingerprintTool to distinguish individual targets.
	Owner    string
	Tool     Tool
	Metadata Metadata
	// Aliases are exact alternative names resolved inside Metadata.Category.
	Aliases []string
	// ReplaceSchema lets an override group replace a built-in tool's parameter
	// schema instead of inheriting it. It has no effect on new tools.
	ReplaceSchema bool
}

type Result struct {
	Private        lune.PrivateReceipt `json:"-"`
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
	ModelProfile, PermissionMode string
	SessionID                    string
	TaskID                       string
	RunID                        string
	ExecutionID                  string
	AgentID                      string
	InvocationID                 string
	AttemptID                    string
	IdempotencyKey               string
	// ToolReadOnly is the effective registration, including host overrides.
	ToolReadOnly bool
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
	Terminal *TerminalSize `json:"terminal,omitempty"`
	// OnOutput receives transient stdout/stderr bytes during Execute only.
	// The consumer owns retention. A streaming executor may leave Output empty.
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

// PathAccess describes one explicitly approved path scope.
type PathAccess string

const (
	PathRead      PathAccess = "read"
	PathReadWrite PathAccess = "read_write"
)

// PathGrant adds an absolute directory to a permission snapshot. The snapshot
// owner determines the grant lifetime.
type PathGrant struct {
	Path   string     `json:"path"`
	Access PathAccess `json:"access"`
}

// PathGrantAllows reports whether one grant covers the requested directory and
// access level. Read-write grants also cover reads.
func PathGrantAllows(grants []PathGrant, requested PathGrant) bool {
	for _, grant := range grants {
		if grant.Covers(requested) {
			return true
		}
	}
	return false
}

// Covers compares already resolved paths and their requested access level.
// Callers remain responsible for resolving symlinks before checking a grant.
func (grant PathGrant) Covers(requested PathGrant) bool {
	if grant.Access != PathReadWrite && grant.Access != requested.Access {
		return false
	}
	root := filepath.Clean(grant.Path)
	candidate := filepath.Clean(requested.Path)
	if filepath.Separator == '\\' {
		if !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(candidate)) {
			return false
		}
		root = strings.ToLower(root)
		candidate = strings.ToLower(candidate)
	} else if filepath.VolumeName(root) != filepath.VolumeName(candidate) {
		return false
	}
	relative, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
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
	// restricted read-only command sandboxes.
	DeniedReadPaths []string `json:"denied_read_paths,omitempty"`
	Network         bool     `json:"network,omitempty"`
	// MinimalRuntime requires an offline Linux mount namespace with only
	// runtime binaries, libraries, the supplied toolchains and private
	// working directories. It rejects extra grants and host visibility.
	MinimalRuntime     bool   `json:"minimal_runtime,omitempty"`
	IsolateHostRuntime bool   `json:"isolate_host_runtime,omitempty"`
	TempDir            string `json:"temp_dir,omitempty"`
	// CacheDir is a host-selected, workspace-scoped persistent cache directory.
	// The Linux sandbox grants write access only to this directory.
	CacheDir string `json:"cache_dir,omitempty"`
	// AdvisoryReadOnly is an explicitly approved offline workspace command.
	// Enforce protected paths and grant only read access where possible.
	// The executor cannot guarantee a read-only workspace.
	AdvisoryReadOnly bool `json:"advisory_read_only,omitempty"`
	// ReadOnlyWorkspace mounts the workspace read-only for callers that request
	// a read-only sandbox so kernel policy refuses workspace writes.
	ReadOnlyWorkspace bool `json:"read_only_workspace,omitempty"`
	HostReadOnly      bool `json:"host_read_only,omitempty"`
}

type readOnlyShellContextKey struct{}

// WithReadOnlyShell marks a command context whose shell must run
// read-only: the workspace is not writable and outbound network is cut.
// Executors use it to fill SandboxPolicy so the restriction is enforced by OS
// sandbox policy when supported.
func WithReadOnlyShell(ctx context.Context, enabled bool) context.Context {
	if ctx == nil || !enabled {
		return ctx
	}
	return context.WithValue(ctx, readOnlyShellContextKey{}, true)
}

// ReadOnlyShell reports whether the context requests a read-only shell.
func ReadOnlyShell(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(readOnlyShellContextKey{}).(bool)
	return enabled
}

type noInteractiveDecisionsContextKey struct{}

// WithNoInteractiveDecisions prevents approval and question callbacks for a
// non-interactive execution. Unapproved operations are reported as blockers.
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

// A successful execution must supply ExitCode, including zero. If the
// effect is uncertain, return ErrOutcomeUnknown instead of a launch error.
type CommandResult struct {
	OutputTruncated bool
	ExitCode        *int
	Output          string
}

// CommandExecutor executes a shell command. The built-in executor enforces
// CommandRequest.Sandbox with the OS. A host override is trusted and must
// enforce the supplied policy itself. Implementations must support concurrent
// calls from separate sessions and should return promptly when ctx is canceled.
type CommandExecutor interface {
	Execute(context.Context, CommandRequest) (CommandResult, error)
}

var ErrInvalidTool = errors.New("invalid tool registration")

// ExecutionBlockerError means non-interactive execution cannot proceed without
// a permission decision. ModelOutput can carry a structured response produced
// by the tool that raised the blocker.
type ExecutionBlockerError struct {
	Tool        string
	Reason      string
	ModelOutput *model.ToolOutput
}

// ToolOutput returns the model-visible blocker output, preferring a structured
// response supplied by the extension that raised the blocker.
func (e *ExecutionBlockerError) ToolOutput() model.ToolOutput {
	if e != nil && e.ModelOutput != nil {
		return *e.ModelOutput
	}
	return model.NewToolOutputText("Execution blocked: " + e.Error())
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

// ErrObservationPending means an existing worker cannot currently be
// inspected. Keep its claim and allow later inspection, never redispatch.
var ErrObservationPending = errors.New("tool worker status temporarily unavailable")

type InvocationResult struct {
	Output  string
	Command *CommandInfo
}

func (c CommandInfo) Outcome(kind string) model.ToolOutcome {
	if c.Status == CommandCancelled {
		kind = model.OutcomeCancelled
	} else if c.Status.Failed(c.ExitCode) && kind != model.OutcomeCancelled {
		kind = model.OutcomeFailure
	}
	return model.ToolOutcome{Kind: kind, CommandStatus: string(c.Status), ExitCode: c.ExitCode}
}

// InvocationLookup reads a previously admitted operation's model-visible
// response. It must never dispatch work. False means the owner cannot verify
// the outcome and the host must retain the unknown-result decision.
type InvocationLookup interface {
	LookupInvocation(context.Context, json.RawMessage) (InvocationResult, bool, error)
}
