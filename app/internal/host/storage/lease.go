package storage

import "context"

// Lease represents exclusive ownership of a session by a runtime instance.
type Lease interface {
	SessionID() string
	Release(ctx context.Context) error
}

// LeaseGuard coordinates session ownership across local processes.
type LeaseGuard interface {
	AcquireSession(ctx context.Context, sessionID string) (Lease, error)
}
