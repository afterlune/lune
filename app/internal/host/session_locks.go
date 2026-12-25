package core

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/afterlune/lune/app/internal/host/storage"
)

var errCoreClosed = errors.New("core is closed")

type sessionLeaseHandle interface {
	Close() error
}

type localLease struct{}

func (localLease) Close() error { return nil }

type guardedSessionLease struct {
	lease storage.Lease
}

func (l guardedSessionLease) Close() error {
	if l.lease == nil {
		return nil
	}
	return l.lease.Release(context.Background())
}

func (c *Core) acquireSessionLock(sessionID string) (sessionLeaseHandle, error) {
	if c.leaseGuard != nil {
		lease, err := c.leaseGuard.AcquireSession(context.Background(), sessionID)
		if err != nil {
			return nil, err
		}
		if lease == nil {
			return nil, errors.New("lease guard returned nil lease")
		}
		return guardedSessionLease{lease: lease}, nil
	}
	return localLease{}, nil
}

type sessionLockEntry struct {
	// Serializes completion, takeover and cancellation for this session.
	// When both locks are needed, take the session inbox before transition.
	transition     sync.Mutex
	lock           sessionLeaseHandle
	runtimeRefs    int
	operationRefs  int
	releasePending bool
	// Inspection alone cannot retain a lease on work it never claimed.
	inspectionOnly bool
}

func (c *Core) beginSessionOpen(sessionID string, mode openMode) error {
	if c == nil || sessionID == "" {
		return errors.New("core and session id are required")
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return errors.New("core is closed")
	}
	if entry := c.sessionLocks[sessionID]; entry != nil {
		entry.runtimeRefs++
		if mode != openReadOnly {
			entry.inspectionOnly = false
		}
		entry.releasePending = false
		c.sessionOps.Add(1)
		c.mu.Unlock()
		return nil
	}
	lock, err := c.acquireSessionLock(sessionID)
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("acquire session lock: %w", err)
	}
	c.sessionLocks[sessionID] = &sessionLockEntry{lock: lock, runtimeRefs: 1, inspectionOnly: mode == openReadOnly}
	c.sessionOps.Add(1)
	c.mu.Unlock()
	return nil
}

func (c *Core) releaseSessionLock(ctx context.Context, sessionID string) error {
	if c == nil || sessionID == "" {
		return nil
	}
	c.mu.Lock()
	entry := c.sessionLocks[sessionID]
	if entry == nil {
		c.mu.Unlock()
		return nil
	}
	if entry.runtimeRefs > 1 {
		entry.runtimeRefs--
		c.mu.Unlock()
		return nil
	}
	if entry.runtimeRefs == 0 {
		c.mu.Unlock()
		return nil
	}
	if c.closing || entry.inspectionOnly {
		entry.runtimeRefs--
		if entry.runtimeRefs > 0 || entry.operationRefs > 0 {
			c.mu.Unlock()
			return nil
		}
		if c.tasks.running(sessionID) || c.queue.isDraining(sessionID) {
			entry.releasePending = true
			c.mu.Unlock()
			return nil
		}
		delete(c.sessionLocks, sessionID)
		lock := entry.lock
		c.mu.Unlock()
		return lock.Close()
	}
	if entry.operationRefs > 0 || c.tasks.running(sessionID) || c.queue.isDraining(sessionID) {
		entry.runtimeRefs--
		entry.releasePending = true
		c.mu.Unlock()
		return nil
	}
	c.sessionOps.Add(1)
	c.mu.Unlock()
	defer c.sessionOps.Done()

	queued, err := c.queue.store.QueuedTurns(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("check queued session work before releasing lock: %w", err)
	}
	if hasExecutableQueuedTurn(queued) {
		c.mu.Lock()
		if current := c.sessionLocks[sessionID]; current == entry {
			if current.runtimeRefs > 1 {
				current.runtimeRefs--
			} else if current.runtimeRefs == 1 {
				current.runtimeRefs--
				current.releasePending = true
			}
		}
		c.mu.Unlock()
		return nil
	}

	c.mu.Lock()
	entry = c.sessionLocks[sessionID]
	if entry == nil {
		c.mu.Unlock()
		return nil
	}
	if entry.runtimeRefs > 1 {
		entry.runtimeRefs--
		c.mu.Unlock()
		return nil
	}
	if entry.runtimeRefs == 0 && entry.operationRefs == 0 {
		delete(c.sessionLocks, sessionID)
		lock := entry.lock
		c.mu.Unlock()
		return lock.Close()
	}
	if entry.operationRefs > 0 {
		entry.runtimeRefs--
		entry.releasePending = true
		c.mu.Unlock()
		return nil
	}
	if c.tasks.running(sessionID) || c.queue.isDraining(sessionID) {
		entry.runtimeRefs--
		entry.releasePending = true
		c.mu.Unlock()
		return nil
	}
	delete(c.sessionLocks, sessionID)
	lock := entry.lock
	c.mu.Unlock()
	return lock.Close()
}

func (c *Core) closeSessionLocksLocked() error {
	var closeErr error
	for sessionID, entry := range c.sessionLocks {
		delete(c.sessionLocks, sessionID)
		closeErr = errors.Join(closeErr, entry.lock.Close())
	}
	return closeErr
}

// withSessionLock serializes a short session-scoped mutation with any runtime
// that owns the session. The lock is released after operation completes unless
// another runtime in this Core still owns it.
func (c *Core) withSessionLock(sessionID string, operation func() error) error {
	if c == nil || sessionID == "" || operation == nil {
		return errors.New("core, session id, and operation are required")
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return errCoreClosed
	}
	entry := c.sessionLocks[sessionID]
	if entry == nil {
		lock, err := c.acquireSessionLock(sessionID)
		if err != nil {
			c.mu.Unlock()
			return fmt.Errorf("acquire session lock: %w", err)
		}
		entry = &sessionLockEntry{lock: lock}
		c.sessionLocks[sessionID] = entry
	}
	entry.operationRefs++
	entry.releasePending = false
	c.sessionOps.Add(1)
	c.mu.Unlock()
	operationErr := operation()
	releaseErr := c.releaseSessionOperation(sessionID, entry)
	c.sessionOps.Done()
	return errors.Join(operationErr, releaseErr)
}

func (c *Core) releaseSessionOperation(sessionID string, expected *sessionLockEntry) error {
	c.mu.Lock()
	entry := c.sessionLocks[sessionID]
	if entry != expected || entry == nil {
		c.mu.Unlock()
		return nil
	}
	entry.operationRefs--
	if entry.operationRefs < 0 {
		c.mu.Unlock()
		return errors.New("session lock operation reference underflow")
	}
	if entry.operationRefs > 0 || entry.runtimeRefs > 0 {
		c.mu.Unlock()
		return nil
	}
	entry.releasePending = true
	c.mu.Unlock()
	return c.releaseIdleSessionLock(sessionID, entry)
}

func (c *Core) releaseIdleSessionLock(sessionID string, expected *sessionLockEntry) error {
	c.mu.Lock()
	entry := c.sessionLocks[sessionID]
	if entry != expected || entry == nil || entry.runtimeRefs > 0 || entry.operationRefs > 0 || c.tasks.running(sessionID) || c.queue.isDraining(sessionID) {
		c.mu.Unlock()
		return nil
	}
	if !entry.releasePending {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	queued, err := c.queue.store.QueuedTurns(context.Background(), sessionID)
	if err != nil {
		return err
	}
	if hasExecutableQueuedTurn(queued) {
		return nil
	}
	c.mu.Lock()
	entry = c.sessionLocks[sessionID]
	if entry != expected || entry == nil || entry.runtimeRefs > 0 || entry.operationRefs > 0 || c.tasks.running(sessionID) || c.queue.isDraining(sessionID) || !entry.releasePending {
		c.mu.Unlock()
		return nil
	}
	delete(c.sessionLocks, sessionID)
	lock := entry.lock
	c.mu.Unlock()
	return lock.Close()
}

func hasExecutableQueuedTurn(queued []storage.QueuedTurn) bool {
	for _, item := range queued {
		if item.Status == storage.QueuedTurnQueued || item.Status == storage.QueuedTurnActive {
			return true
		}
	}
	return false
}

func (c *Core) releasePendingSessionLock(sessionID string) error {
	c.mu.RLock()
	entry := c.sessionLocks[sessionID]
	c.mu.RUnlock()
	return c.releaseIdleSessionLock(sessionID, entry)
}

func (c *Core) ownsSessionLocked(id string) bool { return c.sessionLocks[id] != nil }

// Both callers hold a session reference. A drain registers before entering
// recovery and keeps ownership through its last claim. Check ownership inside
// the gate so an opener cannot mistake a live claim for a crashed execution.
func (c *Core) reconcileOwnedQueue(ctx context.Context, sessionID string, opening bool) error {
	c.mu.RLock()
	entry := c.sessionLocks[sessionID]
	c.mu.RUnlock()
	if entry == nil {
		return errors.New("session runtime is closed")
	}
	if err := lockContext(ctx, &entry.transition); err != nil {
		return err
	}
	// An observer may reopen the session. Never call it under the transition lock.
	var committed []func()
	defer func() {
		entry.transition.Unlock()
		for _, notify := range committed {
			notify()
		}
	}()
	if opening {
		c.mu.RLock()
		busy := c.queue.isDraining(sessionID) || c.tasks.running(sessionID)
		c.mu.RUnlock()
		if busy {
			return nil
		}
	}
	return c.reconcileQueuedTurns(ctx, sessionID, func(q storage.QueuedTurn, out runOutcome) {
		committed = append(committed, func() { c.notifyCommitted(ctx, q, out) })
	})
}

// Each inbox serializes just one session's admission, claim, control and
// steering operations. A slot exists only while an operation holds or waits
// for it. A runtime may be opened or closed while a request waits.
type inboxes struct {
	mu     sync.Mutex
	active map[string]*inbox
}
type inbox struct {
	turn chan struct{}
	refs int
}

func (m *inboxes) enter(ctx context.Context, id string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.active == nil {
		m.active = make(map[string]*inbox)
	}
	slot := m.active[id]
	if slot == nil {
		slot = &inbox{turn: make(chan struct{}, 1)}
		m.active[id] = slot
	}
	slot.refs++
	m.mu.Unlock()
	release := func() {
		m.mu.Lock()
		slot.refs--
		if slot.refs == 0 {
			delete(m.active, id)
		}
		m.mu.Unlock()
	}
	select {
	case slot.turn <- struct{}{}:
		exit := func() { <-slot.turn; release() }
		if err := ctx.Err(); err != nil {
			exit()
			return nil, err
		}
		return exit, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}
