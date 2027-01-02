package tool

import (
	"context"
	"encoding/json"
)

// AuthorizationPrep carries optional tool-supplied authorization details
// back to the registry without coupling the kernel to concrete tool structs.
type AuthorizationPrep struct {
	PathGrant        *PathGrant
	OrdinaryHostRead bool
	Background       bool
	ReadOnlyShell    bool
	ExtraFingerprint string
	// RequireApproval requires a matching user decision even if the host
	// policy allows the operation. A session decision may be reused.
	RequireApproval             bool
	RequireExplicitConfirmation bool
	Reason                      string
}

// AuthorizableTool lets a tool inspect its own arguments during authorization
// (for example, resolving a path grant, command risk, or sandbox policy) and
// enrich the execution context once authorized.
type AuthorizableTool interface {
	PrepareAuthorization(ctx context.Context, args json.RawMessage, mode string, restricted bool) (AuthorizationPrep, error)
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

// FingerprintTool distinguishes targets of the same implementation for
// approval and recovery. Return a stable, non-secret identifier, including
// the device or endpoint when the same tool can be bound to different ones.
type FingerprintTool interface {
	ExecutionFingerprint() string
}

// DeviceReceiptKind requires verification by the tool that suspended the call.
// Neither a free-form answer nor a model-output override can settle this wait.
const DeviceReceiptKind = "device_receipt"

// DeviceReceiptVerifier validates a signed reply against the original
// invocation and returns only the observation allowed into the model context.
// Verification must have no side effects and may run more than once.
type DeviceReceiptVerifier interface {
	VerifyDeviceReceipt(ctx context.Context, waitID string, metadata json.RawMessage, receipt string) (string, error)
}

// ApprovalArgumentNormalizer lets a tool canonicalize the arguments stored in
// a session approval without coupling Core to tool-specific fields.
type ApprovalArgumentNormalizer interface {
	NormalizeApprovalArguments(args json.RawMessage, fingerprint string) json.RawMessage
}

// SelfBudgetedTool lets a tool declare that it already applies output-budget
// truncation to its own output.
type SelfBudgetedTool interface {
	SelfBudgetsOutput() bool
}
