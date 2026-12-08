package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/afterlune/lune/core/internal/session"
	"github.com/afterlune/lune/core/storage"
)

var errCoreClosed = errors.New("core is closed")

type sessionLeaseHandle interface {
	Epoch() int64
	Lost() <-chan struct{}
	Close() error
}

type fileLockLease struct {
	lock *session.FileLock
}

func (fileLockLease) Epoch() int64          { return 0 }
func (fileLockLease) Lost() <-chan struct{} { return nil }
func (l fileLockLease) Close() error {
	if l.lock == nil {
		return nil
	}
	return l.lock.Close()
}

type guardedSessionLease struct {
	lease storage.Lease
}

func (l guardedSessionLease) Epoch() int64 {
	if l.lease == nil {
		return 0
	}
	return l.lease.Epoch()
}

func (l guardedSessionLease) Lost() <-chan struct{} {
	if l.lease == nil {
		return nil
	}
	return l.lease.Lost()
}

func (l guardedSessionLease) Close() error {
	if l.lease == nil {
		return nil
	}
	return l.lease.Release(context.Background())
}

func sessionLeaseLost(lock sessionLeaseHandle) bool {
	if lock == nil {
		return false
	}
	lost := lock.Lost()
	if lost == nil {
		return false
	}
	select {
	case <-lost:
		return true
	default:
		return false
	}
}

func (c *Core) refreshLostSessionLockLocked(sessionID string, entry *sessionLockEntry) (sessionLeaseHandle, error) {
	newLock, err := c.acquireSessionLock(sessionID)
	if err != nil {
		if entry.runtimeRefs == 0 && entry.operationRefs == 0 && !c.sessionIsRunningLocked(sessionID) && !c.queueDraining[sessionID] {
			delete(c.sessionLocks, sessionID)
			return entry.lock, fmt.Errorf("acquire session lock: %w", err)
		}
		return nil, fmt.Errorf("acquire session lock: %w", err)
	}
	stale := entry.lock
	entry.lock = newLock
	return stale, nil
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
	lock, err := session.AcquireSessionLock(c.stateDir, sessionID)
	if err != nil {
		return nil, err
	}
	return fileLockLease{lock: lock}, nil
}

func (c *Core) sessionLease(sessionID string) sessionLeaseHandle {
	if c == nil || sessionID == "" {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if entry := c.sessionLocks[sessionID]; entry != nil {
		return entry.lock
	}
	return nil
}

func (c *Core) withSessionLeaseContext(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		return nil
	}
	if _, bound := storage.LeaseEpochFromContext(ctx); bound {
		return ctx
	}
	lease := c.sessionLease(sessionID)
	if lease == nil {
		return ctx
	}
	if epoch := lease.Epoch(); epoch > 0 {
		return storage.WithLeaseEpoch(ctx, epoch)
	}
	return ctx
}

// bindExecutionLease pins the epoch and cancellation to this execution, even
// if another execution later acquires a lease for the same session.
func bindExecutionLease(ctx context.Context, lease sessionLeaseHandle) (context.Context, context.CancelFunc) {
	if lease == nil {
		return context.WithCancel(ctx)
	}
	ctx, cancel := context.WithCancel(storage.WithLeaseEpoch(ctx, lease.Epoch()))
	if lost := lease.Lost(); lost != nil {
		select {
		case <-lost:
			cancel()
		default:
			go func() {
				select {
				case <-lost:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
	}
	return ctx, cancel
}

type sessionLockEntry struct {
	lock           sessionLeaseHandle
	runtimeRefs    int
	operationRefs  int
	releasePending bool
}

func (c *Core) beginSessionOpen(sessionID string) error {
	if c == nil || sessionID == "" {
		return errors.New("core and session id are required")
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return errors.New("core is closed")
	}
	if entry := c.sessionLocks[sessionID]; entry != nil {
		var staleLock sessionLeaseHandle
		if sessionLeaseLost(entry.lock) {
			var err error
			staleLock, err = c.refreshLostSessionLockLocked(sessionID, entry)
			if err != nil {
				c.mu.Unlock()
				if staleLock != nil {
					_ = staleLock.Close()
				}
				return err
			}
		}
		entry.runtimeRefs++
		entry.releasePending = false
		c.sessionOps.Add(1)
		c.mu.Unlock()
		if staleLock != nil {
			_ = staleLock.Close()
		}
		return nil
	}
	lock, err := c.acquireSessionLock(sessionID)
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("acquire session lock: %w", err)
	}
	c.sessionLocks[sessionID] = &sessionLockEntry{lock: lock, runtimeRefs: 1}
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
	if c.closing {
		entry.runtimeRefs--
		if entry.runtimeRefs > 0 || entry.operationRefs > 0 {
			c.mu.Unlock()
			return nil
		}
		if c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] {
			entry.releasePending = true
			c.mu.Unlock()
			return nil
		}
		delete(c.sessionLocks, sessionID)
		lock := entry.lock
		c.mu.Unlock()
		return lock.Close()
	}
	if entry.operationRefs == 0 && !c.sessionIsRunningLocked(sessionID) && !c.queueDraining[sessionID] && sessionLeaseLost(entry.lock) {
		delete(c.sessionLocks, sessionID)
		lock := entry.lock
		c.mu.Unlock()
		return lock.Close()
	}
	if entry.operationRefs > 0 || c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] {
		entry.runtimeRefs--
		entry.releasePending = true
		c.mu.Unlock()
		return nil
	}
	c.sessionOps.Add(1)
	c.mu.Unlock()
	defer c.sessionOps.Done()

	queued, err := c.sessions.QueuedTurns(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("check queued session work before releasing lock: %w", err)
	}
	if hasExecutableQueuedTurn(queued) {
		c.mu.Lock()
		if current := c.sessionLocks[sessionID]; current == entry {
			if sessionLeaseLost(current.lock) && current.runtimeRefs <= 1 && current.operationRefs == 0 && !c.sessionIsRunningLocked(sessionID) && !c.queueDraining[sessionID] {
				delete(c.sessionLocks, sessionID)
				lock := current.lock
				c.mu.Unlock()
				return lock.Close()
			}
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
	if c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] {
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
	var staleLock sessionLeaseHandle
	if entry == nil {
		lock, err := c.acquireSessionLock(sessionID)
		if err != nil {
			c.mu.Unlock()
			return fmt.Errorf("acquire session lock: %w", err)
		}
		entry = &sessionLockEntry{lock: lock}
		c.sessionLocks[sessionID] = entry
	} else if sessionLeaseLost(entry.lock) {
		var err error
		staleLock, err = c.refreshLostSessionLockLocked(sessionID, entry)
		if err != nil {
			c.mu.Unlock()
			if staleLock != nil {
				_ = staleLock.Close()
			}
			return err
		}
	}
	entry.operationRefs++
	entry.releasePending = false
	c.sessionOps.Add(1)
	c.mu.Unlock()
	if staleLock != nil {
		_ = staleLock.Close()
	}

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
	if entry != expected || entry == nil || entry.runtimeRefs > 0 || entry.operationRefs > 0 || c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] {
		c.mu.Unlock()
		return nil
	}
	if sessionLeaseLost(entry.lock) {
		delete(c.sessionLocks, sessionID)
		lock := entry.lock
		c.mu.Unlock()
		return lock.Close()
	}
	if !entry.releasePending {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	queued, err := c.sessions.QueuedTurns(context.Background(), sessionID)
	if err != nil {
		return err
	}
	if hasExecutableQueuedTurn(queued) {
		c.mu.Lock()
		entry = c.sessionLocks[sessionID]
		if entry == expected && entry != nil && entry.runtimeRefs == 0 && entry.operationRefs == 0 && !c.sessionIsRunningLocked(sessionID) && !c.queueDraining[sessionID] && sessionLeaseLost(entry.lock) {
			delete(c.sessionLocks, sessionID)
			lock := entry.lock
			c.mu.Unlock()
			return lock.Close()
		}
		c.mu.Unlock()
		return nil
	}
	c.mu.Lock()
	entry = c.sessionLocks[sessionID]
	if entry != expected || entry == nil || entry.runtimeRefs > 0 || entry.operationRefs > 0 || c.sessionIsRunningLocked(sessionID) || c.queueDraining[sessionID] || (!entry.releasePending && !sessionLeaseLost(entry.lock)) {
		c.mu.Unlock()
		return nil
	}
	delete(c.sessionLocks, sessionID)
	lock := entry.lock
	c.mu.Unlock()
	return lock.Close()
}

func hasExecutableQueuedTurn(queued []session.QueuedTurn) bool {
	for _, item := range queued {
		if item.Status == session.QueuedTurnQueued || item.Status == session.QueuedTurnActive {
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
