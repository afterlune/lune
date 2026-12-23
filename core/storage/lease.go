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

// WithoutLeaseEpoch keeps cancellation while switching to a different session owner.
func WithoutLeaseEpoch(ctx context.Context) context.Context {
	return context.WithValue(ctx, leaseEpochContextKey{}, int64(0))
}

// LeaseEpochFromContext extracts any fencing epoch attached to ctx.
func LeaseEpochFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	epoch, ok := ctx.Value(leaseEpochContextKey{}).(int64)
	return epoch, ok && epoch > 0
}
