package runtime

import (
	"errors"
	"fmt"
)

// WithIdleRuntimeConfigLock runs fn while holding the runtime configuration lock
// and after confirming the Core is open with no running tasks.
func (c *Core) WithIdleRuntimeConfigLock(action string, fn func() error) error {
	if c == nil {
		return errors.New("core is unavailable")
	}
	if action == "" {
		action = "change runtime configuration"
	}
	if !c.runtimeConfigMu.TryLock() {
		return fmt.Errorf("cannot %s while a task is running", action)
	}
	defer c.runtimeConfigMu.Unlock()
	c.mu.RLock()
	closed := c.closed || c.closing
	running := c.hasRunningTasksLocked()
	c.mu.RUnlock()
	if closed {
		return errors.New("core is closed")
	}
	if running {
		return fmt.Errorf("cannot %s while a task is running", action)
	}
	return fn()
}
