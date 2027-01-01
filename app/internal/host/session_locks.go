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

func (c *Core) acquireSessionLock(ctx context.Context, sessionID string) (sessionLeaseHandle, error) {
	if c.leaseGuard != nil {
		lease, err := c.leaseGuard.AcquireSession(ctx, sessionID)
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
	transition    sync.Mutex
	lock          sessionLeaseHandle
	runtimeRefs   int
	operationRefs int

	// Inspection alone cannot retain a lease on work it never claimed.
	inspectionOnly bool
}

func (c *Core) retainSession(ctx context.Context, id string, runtime, inspection bool) (*sessionLockEntry, error) {
	leave, err := c.tasks.leases.enter(ctx, id)
	if err != nil {
		return nil, err
	}
	defer leave()
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return nil, errCoreClosed
	}
	c.sessionOps.Add(1)
	entry := c.tasks.lease(id)
	if entry == nil {
		c.mu.Unlock()
		handle, err := c.acquireSessionLock(ctx, id)
		if err != nil {
			c.sessionOps.Done()
			return nil, fmt.Errorf("acquire session lock: %w", err)
		}
		c.mu.Lock()
		if c.closed || c.closing {
			c.mu.Unlock()
			defer c.sessionOps.Done()
			return nil, errors.Join(errCoreClosed, handle.Close())
		}
		entry = &sessionLockEntry{lock: handle, inspectionOnly: inspection}
		c.tasks.ensure(id).lease = entry
	}
	if runtime {
		entry.runtimeRefs++
		if !inspection {
			entry.inspectionOnly = false
		}
	} else {
		entry.operationRefs++
	}

	c.mu.Unlock()
	return entry, nil
}

func (c *Core) beginSessionOpen(ctx context.Context, id string, mode openMode) error {
	_, err := c.retainSession(ctx, id, true, mode == openReadOnly)
	return err
}

func (c *Core) releaseSessionLock(ctx context.Context, id string) error {
	return c.releaseReference(ctx, id, true, nil)
}

// Keep the last runtime reference until the durable queue check succeeds so
// callers can retry Close. A short mutation has no handle to retry with.
func (c *Core) releaseReference(ctx context.Context, id string, runtime bool, expected *sessionLockEntry) error {
	leave, err := c.tasks.leases.enter(ctx, id)
	if err != nil {
		return err
	}
	defer leave()
	c.mu.Lock()
	o := c.tasks.byID[id]
	if o == nil || o.lease == nil || expected != nil && o.lease != expected {
		c.mu.Unlock()
		return nil
	}
	entry := o.lease
	if runtime {
		if entry.runtimeRefs == 0 {
			c.mu.Unlock()
			return nil
		}
		entry.runtimeRefs--
	} else if expected == nil {
		entry.operationRefs--
	}
	if entry.runtimeRefs > 0 || entry.operationRefs > 0 || o.draining || o.live != nil {
		c.mu.Unlock()
		return nil
	}
	if !c.closing && !entry.inspectionOnly {
		c.sessionOps.Add(1)
		defer c.sessionOps.Done()
		c.mu.Unlock()
		queued, err := c.queue.store.QueuedTurns(ctx, id)
		c.mu.Lock()
		if err != nil {
			if runtime {
				entry.runtimeRefs++
			}
			c.mu.Unlock()
			return fmt.Errorf("check queued session work before releasing lock: %w", err)
		}
		if hasExecutableQueuedTurn(queued) || o.draining || o.live != nil {
			c.mu.Unlock()
			return nil
		}
	}
	o.lease = nil
	if o.hub == nil && o.live == nil && len(o.approvals) == 0 && len(o.executions) == 0 {
		delete(c.tasks.byID, id)
	}
	c.mu.Unlock()
	return entry.lock.Close()
}

func (c *Core) closeSessionLocks() error {
	c.mu.Lock()
	var locks []sessionLeaseHandle
	for _, o := range c.tasks.byID {
		if o.hub != nil {
			o.hub.close()
		}
		if o.lease != nil {
			locks = append(locks, o.lease.lock)
			o.lease = nil
		}
	}
	c.mu.Unlock()
	var err error
	for _, lock := range locks {
		err = errors.Join(err, lock.Close())
	}
	return err
}

// withSessionLock serializes a short session-scoped mutation with any runtime
// that owns the session. The lock is released after operation completes unless
// another runtime in this Core still owns it.
func (c *Core) withSessionLock(sessionID string, operation func() error) error {
	if c == nil || sessionID == "" || operation == nil {
		return errors.New("core, session id, and operation are required")
	}
	_, err := c.retainSession(context.Background(), sessionID, false, false)
	if err != nil {
		return err
	}
	defer c.sessionOps.Done()
	operationErr := operation()
	releaseErr := c.releaseReference(context.Background(), sessionID, false, nil)
	return errors.Join(operationErr, releaseErr)
}

func hasExecutableQueuedTurn(queued []storage.QueuedTurn) bool {
	if len(queued) == 0 {
		return false
	}
	// A manual wait blocks the tail. A scheduled retry belongs to the
	// current process until it fires or a user pauses recovery.
	head := queued[0]
	return head.Status == storage.QueuedTurnQueued || head.Status == storage.QueuedTurnActive || retryPending(head)
}

func (c *Core) releasePendingSessionLock(sessionID string) error {
	c.mu.RLock()
	entry := c.tasks.lease(sessionID)
	c.mu.RUnlock()
	if entry == nil {
		return nil
	}
	return c.releaseReference(context.Background(), sessionID, false, entry)
}

func (c *Core) ownsSessionLocked(id string) bool { return c.tasks.lease(id) != nil }

// Both callers hold a session reference. A drain registers before entering
// recovery and keeps ownership through its last claim. Check ownership inside
// the gate so an opener cannot mistake a live claim for a crashed execution.
func (c *Core) reconcileOwnedQueue(ctx context.Context, sessionID string, opening bool) error {
	c.mu.RLock()
	entry := c.tasks.lease(sessionID)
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
		busy := c.tasks.isDraining(sessionID) || c.tasks.running(sessionID)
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

func (c *Core) sessionActivity(id string) (closed, running, draining bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.closed || c.closing, c.tasks.running(id), c.tasks.isDraining(id)
}
func (c *Core) beginOperation() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closing {
		return errCoreClosed
	}
	c.sessionOps.Add(1)
	return nil
}
