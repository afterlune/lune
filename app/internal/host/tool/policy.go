package tool

import (
	"context"
	"encoding/json"
)

// PermissionDecisionKind describes the authorization outcome for one tool call.
type PermissionDecisionKind string

const (
	PermissionAllow           PermissionDecisionKind = "allow"
	PermissionDeny            PermissionDecisionKind = "deny"
	PermissionRequireApproval PermissionDecisionKind = "require_approval"
)

// PermissionEvaluation supplies the full context for a custom PermissionPolicy.
type PermissionEvaluation struct {
	Mode            string
	Tool            string
	AgentID         string
	Arguments       json.RawMessage
	Metadata        Metadata
	PathGrant       *PathGrant
	Fingerprint     string
	CallIdentity    CallIdentity
	DefaultDecision PermissionDecisionKind
	SessionApproved bool
	PathApproved    bool
}

// PermissionVerdict is the decision returned by a custom PermissionPolicy.
type PermissionVerdict struct {
	Decision  PermissionDecisionKind
	Reason    string
	PathGrant *PathGrant
}

// PermissionPolicy overrides built-in tool authorization decisions while
// preserving Core's durable approval continuation and session approval ledger.
type PermissionPolicy interface {
	Authorize(ctx context.Context, eval PermissionEvaluation) (PermissionVerdict, error)
}

// DefaultDecisionPolicy lets the scheduler prove that preflight needs no
// custom decision for a tool. Execution always calls Authorize.
type DefaultDecisionPolicy interface {
	UsesDefaultDecision(tool string) bool
}

// ToolVisibilityPolicy is optionally implemented by a PermissionPolicy to
// customize which registered tools are advertised to models under a given mode.
type ToolVisibilityPolicy interface {
	ToolVisible(ctx context.Context, name string, metadata Metadata, mode string, defaultVisible bool) bool
}

// ToolInvocation describes one authorized tool execution passed to an Interceptor.
type ToolInvocation struct {
	CallID       string
	Name         string
	Arguments    json.RawMessage
	Metadata     Metadata
	CallIdentity CallIdentity
}

// ToolInvoker invokes the next interceptor or the underlying tool implementation.
type ToolInvoker func(ctx context.Context, inv ToolInvocation) Result

// Interceptor wraps authorized tool executions (for audit logging, rate limits,
// argument/output redaction, or custom guardrails). Interceptors execute inside
// Core's idempotency boundary so recovered cached tool outputs are not re-invoked.
type Interceptor func(ctx context.Context, inv ToolInvocation, next ToolInvoker) Result
