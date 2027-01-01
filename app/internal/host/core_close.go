package core

import (
	"context"
	"errors"
	"time"

	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

func (c *Core) Close(ctx context.Context) error {
	return c.close(ctx, false)
}

// BeginShutdown closes Core admission and cancels active turns. Hosts should
// call it as soon as they receive a shutdown signal, before joining RPC calls.
func (c *Core) BeginShutdown() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.closeDone != nil || c.preserveOnClose {
		return nil
	}
	if c.closing {
		return errors.New("core is already closing")
	}
	c.closing = true
	c.preserveOnClose = true
	c.tasks.cancelAll()
	return nil
}

// Shutdown stops queue admission and pauses active turns before closing Core.
// Standalone hosts call it after stopping and joining their RPC handlers.
func (c *Core) Shutdown(ctx context.Context) error {
	return c.close(ctx, true)
}

func (c *Core) close(ctx context.Context, preserve bool) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return nil
	}
	if preserve {
		if err := c.BeginShutdown(); err != nil {
			return err
		}
	}
	var attempt chan struct{}
	for {
		c.mu.Lock()
		if c.closeDone != nil {
			done := c.closeDone
			c.mu.Unlock()
			return c.waitClosed(ctx, done)
		}
		if c.closed {
			c.mu.Unlock()
			return nil
		}
		if waiting := c.closeAttempt; waiting != nil {
			c.mu.Unlock()
			select {
			case <-waiting:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		attempt = make(chan struct{})
		c.closeAttempt = attempt
		c.mu.Unlock()
		break
	}
	defer func() {
		c.mu.Lock()
		if c.closeAttempt == attempt {
			c.closeAttempt = nil
			close(attempt)
		}
		c.mu.Unlock()
	}()
	runtimeConfigLocked := c.settings.lifecycle.TryLock()
	closingAfterQueueDrain := false
	c.mu.Lock()
	if c.closeDone != nil {
		done := c.closeDone
		c.mu.Unlock()
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
		return c.waitClosed(ctx, done)
	}
	if c.closed {
		c.mu.Unlock()
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
		return nil
	}
	if c.closing && !(preserve && c.preserveOnClose) {
		c.mu.Unlock()
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
		return errors.New("core is already closing")
	}
	if !preserve && c.tasks.anyRunning() {
		c.mu.Unlock()
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
		return errors.New("cannot close core while a task is running")
	}
	if preserve {
		c.mu.Unlock()
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
		if err := c.queue.wait(ctx); err != nil {
			if !preserve {
				c.abortClose()
			}
			return err
		}
		if err := lockContext(ctx, &c.settings.lifecycle); err != nil {
			if !preserve {
				c.abortClose()
			}
			return err
		}
		runtimeConfigLocked = true
		closingAfterQueueDrain = true
		c.mu.Lock()
	} else if !runtimeConfigLocked {
		if c.tasks.idle() {
			c.mu.Unlock()
			return errors.New("cannot close core while runtime configuration changes are active")
		}
		c.closing = true
		c.mu.Unlock()
		if err := c.queue.wait(ctx); err != nil {
			c.mu.Lock()
			c.closing = false
			c.mu.Unlock()
			return err
		}
		if err := lockContext(ctx, &c.settings.lifecycle); err != nil {
			c.mu.Lock()
			c.closing = false
			c.mu.Unlock()
			return err
		}
		runtimeConfigLocked = true
		closingAfterQueueDrain = true
		c.mu.Lock()
	} else {
		c.closing = true
	}
	defer func() {
		if runtimeConfigLocked {
			c.settings.lifecycle.Unlock()
		}
	}()
	if !closingAfterQueueDrain && c.tasks.anyRunning() {
		c.closing = false
		c.mu.Unlock()
		return errors.New("cannot close core while a task is running")
	}
	if !closingAfterQueueDrain && !c.tasks.idle() {
		c.mu.Unlock()
		c.settings.lifecycle.Unlock()
		runtimeConfigLocked = false
		if err := c.queue.wait(ctx); err != nil {
			c.mu.Lock()
			c.closing = false
			c.mu.Unlock()
			return err
		}
		if err := lockContext(ctx, &c.settings.lifecycle); err != nil {
			c.mu.Lock()
			c.closing = false
			c.mu.Unlock()
			return err
		}
		runtimeConfigLocked = true
		closingAfterQueueDrain = true
		c.mu.Lock()
	}
	waiters := c.tasks.takeAllWaiters()
	var approvals []pendingApproval
	for _, o := range c.tasks.byID {
		for _, a := range o.approvals {
			approvals = append(approvals, a)
		}
		o.approvals = nil
	}
	// Terminal command observers append events through Core and may need c.mu.
	// Keep new work out via c.closing, but release the lock while joining them.
	c.mu.Unlock()
	for _, waiter := range waiters {
		notifyTurnWaiter(waiter, errors.New("core is closing"))
	}
	for _, pending := range approvals {
		select {
		case pending.response <- publictool.ApprovalDeny:
		default:
		}
	}
	if err := waitContext(ctx, &c.sessionOps); err != nil {
		if !preserve {
			c.abortClose()
		}
		return err
	}
	c.mu.Lock()
	c.closeDone = make(chan struct{})
	done := c.closeDone
	c.mu.Unlock()
	go c.finishClose()
	return c.waitClosed(ctx, done)
}

func (c *Core) abortClose() {
	c.mu.Lock()
	c.closing = false
	c.preserveOnClose = false
	c.mu.Unlock()
}

func (c *Core) waitClosed(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return c.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Once resource shutdown starts, keep admission closed even if a waiter leaves.
// Storage remains open until every active tool or extension operation has
// released its ownership.
func (c *Core) finishClose() {
	c.mu.Lock()
	for _, timer := range c.retries {
		timer.Stop()
	}
	c.retries = nil
	c.mu.Unlock()
	// Shutdown hooks can unregister tools and publish final events. Admission
	// is already closed. Join them without holding Core.mu and before storage.
	closeExt := c.extensions.shutdown(context.Background())
	var closeSessions, closeRegistry error
	if c.ownSessions && c.sessions != nil {
		closeSessions = c.sessions.Close()
	}
	if c.registry != nil {
		closeRegistry = c.registry.Close()
	}
	closeLocks := c.closeSessionLocks()
	c.mu.Lock()
	c.closeErr = errors.Join(c.shutdownDrainErr, closeSessions, closeRegistry, closeLocks, closeExt)
	c.closed = true
	c.closing = false
	close(c.closeDone)
	c.mu.Unlock()
}

// WaitForIdle is called after detaching the last frontend. Observe only
// this Core's work, never unrelated queues in the shared workspace.
func (c *Core) WaitForIdle(ctx context.Context) error {
	for {
		c.mu.RLock()
		busy := c.tasks.anyRunning() || !c.tasks.idle() || len(c.retries) > 0
		c.mu.RUnlock()
		if !busy {
			// The previous drain may still be releasing its lease or
			// registering its next timer. Join it before deciding to exit.
			if err := c.queue.wait(ctx); err != nil {
				return err
			}
			c.mu.RLock()
			idle := !c.tasks.anyRunning() && c.tasks.idle() && len(c.retries) == 0
			c.mu.RUnlock()
			if idle {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(75 * time.Millisecond):
		}
	}
}
