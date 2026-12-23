package memory

import (
	"context"
	"sync"

	"github.com/afterlune/lune/app/internal/host/storage"
)

// LeaseGuard is an in-memory storage.LeaseGuard enforcing exclusive session
// ownership across Core instances that share the same guard.
type LeaseGuard struct {
	mu     sync.Mutex
	next   int64
	active map[string]int64
}

var _ storage.LeaseGuard = (*LeaseGuard)(nil)

// NewLeaseGuard creates an empty in-memory LeaseGuard.
func NewLeaseGuard() *LeaseGuard {
	return &LeaseGuard{active: make(map[string]int64)}
}

func (g *LeaseGuard) AcquireSession(_ context.Context, sessionID string) (storage.Lease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, held := g.active[sessionID]; held {
		return nil, storage.ErrSessionInUse
	}
	g.next++
	epoch := g.next
	g.active[sessionID] = epoch
	return &memoryLease{guard: g, sessionID: sessionID, epoch: epoch}, nil
}

type memoryLease struct {
	guard     *LeaseGuard
	sessionID string
	epoch     int64
	once      sync.Once
}

func (l *memoryLease) SessionID() string     { return l.sessionID }
func (l *memoryLease) Epoch() int64          { return l.epoch }
func (l *memoryLease) Lost() <-chan struct{} { return nil }
func (l *memoryLease) Release(context.Context) error {
	l.once.Do(func() {
		l.guard.mu.Lock()
		if cur, ok := l.guard.active[l.sessionID]; ok && cur == l.epoch {
			delete(l.guard.active, l.sessionID)
		}
		l.guard.mu.Unlock()
	})
	return nil
}
