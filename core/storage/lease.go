package storage

import "context"

// Lease represents exclusive ownership of a session by a runtime instance.
type Lease interface {
	SessionID() string
	Epoch() int64
	Lost() <-chan struct{}
	Release(ctx context.Context) error
}

// LeaseGuard coordinates session ownership across processes or nodes.
type LeaseGuard interface {
	AcquireSession(ctx context.Context, sessionID string) (Lease, error)
}

type leaseEpochContextKey struct{}

// WithLeaseEpoch attaches the monotonically increasing fencing epoch for
// store writes performed under an active session lease.
func WithLeaseEpoch(ctx context.Context, epoch int64) context.Context {
	if ctx == nil || epoch <= 0 {
		return ctx
	}
	return context.WithValue(ctx, leaseEpochContextKey{}, epoch)
}

// LeaseEpochFromContext extracts any fencing epoch attached to ctx.
func LeaseEpochFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	epoch, ok := ctx.Value(leaseEpochContextKey{}).(int64)
	return epoch, ok && epoch > 0
}

type ControlSignalKind string

const (
	ControlInterrupt ControlSignalKind = "interrupt"
	ControlWakeQueue ControlSignalKind = "wake_queue"
)

// ControlSignal delivers out-of-band execution control notifications across instances.
type ControlSignal struct {
	Kind        ControlSignalKind `json:"kind"`
	SessionID   string            `json:"session_id"`
	ExecutionID string            `json:"execution_id,omitempty"`
}

// ControlChannel broadcasts and receives cross-instance runtime control signals.
type ControlChannel interface {
	PublishControl(ctx context.Context, signal ControlSignal) error
	SubscribeControl(ctx context.Context) (<-chan ControlSignal, func(), error)
}
