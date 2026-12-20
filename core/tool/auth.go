package tool

import (
	"context"
	"encoding/json"
)

// AuthorizationPrep carries optional tool-supplied authorization details
// back to the registry without coupling the kernel to concrete tool structs.
type AuthorizationPrep struct {
	PathGrant                    *PathGrant
	OrdinaryHostRead             bool
	OfflineCommand               bool
	NetworkCommand               bool
	Background                   bool
	PlanReadOnlyShell            bool
	ExtraFingerprint             string
	PlanSandboxUnavailableReason string
	RequireExplicitConfirmation  bool
	Reason                       string
}

// AuthorizableTool lets a tool inspect its own arguments during authorization
// (for example, resolving a path grant, command risk, or sandbox policy) and
// enrich the execution context once authorized.
type AuthorizableTool interface {
	PrepareAuthorization(ctx context.Context, args json.RawMessage, mode string, planMode bool) (AuthorizationPrep, error)
	FinalizeAuthorization(ctx context.Context, args json.RawMessage, prep AuthorizationPrep) (context.Context, error)
}

// StreamReadableTool declares whether a read-only tool call is valid for
// speculative execution while the model stream is still arriving.
type StreamReadableTool interface {
	ValidStreamRead(args json.RawMessage) bool
}

// FallbackOwnerTool lets an overridden built-in tool reclaim calls for state
// it already owns (for example, a command ID started before an override).
type FallbackOwnerTool interface {
	OwnsCall(ctx context.Context, args json.RawMessage) bool
}

// AvailabilityTool lets a tool report whether its runtime dependencies are
// currently available under ctx.
type AvailabilityTool interface {
	Available(ctx context.Context) bool
}

// FingerprintTool lets a tool append implementation identity details to the
// approval fingerprint.
type FingerprintTool interface {
	ExecutionFingerprint() string
}

// SelfBudgetedTool lets a tool declare that it already applies output-budget
// truncation to its own output.
type SelfBudgetedTool interface {
	SelfBudgetsOutput() bool
}

// ReadOnlySandboxTool lets a command tool declare whether it can enforce a
// read-only, network-isolated OS sandbox (used for read-only/Plan visibility).
type ReadOnlySandboxTool interface {
	SupportsReadOnlySandbox() bool
}
