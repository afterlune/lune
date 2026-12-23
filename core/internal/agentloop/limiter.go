package agentloop

import (
	"context"
	"sync"
)

// Limiter caps active steps across all sessions, including turns that started
// before a configuration reload. Waiting parents do not hold a slot.
type Limiter struct {
	mu                     sync.Mutex
	active, limit, ceiling int
	changed                chan struct{}
}

func NewLimiter(limit, ceiling int) *Limiter {
	l := &Limiter{ceiling: ceiling}
	l.SetLimit(limit)
	return l
}

func (l *Limiter) SetLimit(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ceiling > 0 {
		n = min(n, l.ceiling)
	}
	l.limit = n
	l.wake()
}

func (l *Limiter) wake() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

func (l *Limiter) acquire(ctx context.Context) error {
	l.mu.Lock()
	for l.active >= l.limit {
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		wait := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
		l.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		l.mu.Unlock()
		return err
	}
	l.active++
	l.mu.Unlock()
	return nil
}

func (l *Limiter) release() {
	l.mu.Lock()
	l.active--
	l.wake()
	l.mu.Unlock()
}
