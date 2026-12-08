package mcp

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/mcpapi"
)

var errHTTPUnavailable = errors.New("MCP HTTP transport unavailable")
var errOverrideRegistration = errors.New("MCP override registration was rejected")
var errOverrideProcessExit = errors.New("MCP stdio server exited")

func (manager *Manager) activate(name string, force, rememberIntent bool) error {
	manager.mu.Lock()
	generation := manager.generations[name]
	manager.mu.Unlock()
	err := manager.connectServer(context.Background(), name, force)
	if err == nil {
		return nil
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	config, configured := manager.servers[name]
	if manager.closed || !configured || manager.generations[name] != generation || errors.Is(err, ErrServerLifecycleChanged) {
		return err
	}
	manager.errors[name] = err.Error()
	if len(config.ToolOverrides) == 0 {
		return err
	}
	if instance := manager.instances[name]; instance != nil {
		if !instance.retiring {
			return err
		}
		manager.detachOverrideLocked(name, instance)
	}
	if !errors.Is(err, errOverrideRegistration) && (rememberIntent || manager.enabled[name]) {
		manager.enabled[name] = true
		manager.startRetryLocked(name, config, "startup_failed")
	}
	return err
}

func (manager *Manager) reportOverrideLocked(name string, config projectconfig.MCPServerConfig, implementation, reason string) {
	if manager.onOverrideChange != nil && len(config.ToolOverrides) != 0 {
		manager.onOverrideChange(mcpapi.OverrideChange{
			Server: name, Tools: slices.Sorted(maps.Keys(config.ToolOverrides)),
			Implementation: implementation, Reason: reason,
		})
	}
}

func (manager *Manager) stopRetryLocked(name string) {
	if cancel := manager.retrying[name]; cancel != nil {
		delete(manager.retrying, name)
		cancel()
	}
}

func (manager *Manager) startRetryLocked(name string, config projectconfig.MCPServerConfig, reason string) {
	if manager.retrying[name] != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager.retrying[name] = cancel
	manager.reportOverrideLocked(name, config, "builtin", reason)
	manager.background.Add(1)
	go manager.retryOverride(ctx, name)
}

func (manager *Manager) retryOverride(ctx context.Context, name string) {
	defer manager.background.Done()
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := manager.connectServer(ctx, name, false); err != nil {
			manager.mu.Lock()
			if ctx.Err() == nil {
				manager.errors[name] = err.Error()
			}
			manager.mu.Unlock()
			continue
		}
		return
	}
}

func (manager *Manager) watchOverrideLocked(name string, instance *serverInstance, stdio *stdioTransport) {
	manager.background.Add(1)
	go func() {
		defer manager.background.Done()
		<-stdio.processDone
		manager.failOverride(name, instance, errOverrideProcessExit)
	}()
}

func (manager *Manager) failOverride(name string, instance *serverInstance, failure error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed || manager.instances[name] != instance || instance.retiring || !manager.enabled[name] {
		return
	}
	manager.errors[name] = failure.Error()
	manager.detachOverrideLocked(name, instance)
	manager.startRetryLocked(name, instance.config, "connection_lost")
}

func (manager *Manager) detachOverrideLocked(name string, instance *serverInstance) {
	delete(manager.instances, name)
	manager.unregister(name, instance)
	manager.background.Add(1)
	go func() {
		defer manager.background.Done()
		instance.hostOperationsWG.Wait()
		_ = instance.client.Close()
	}()
}

func (manager *Manager) probeOverride(name string, instance *serverInstance) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed || manager.instances[name] != instance || instance.retiring || instance.probing {
		return
	}
	instance.probing = true
	manager.background.Add(1)
	go func() {
		defer manager.background.Done()
		defer func() {
			manager.mu.Lock()
			instance.probing = false
			manager.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := withServerOperation(manager, ctx, name, instance, func(ctx context.Context, instance *serverInstance) (struct{}, error) {
			tools, err := manager.listTools(ctx, name, instance)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, validateToolOverrides(name, instance.config, tools)
		})
		if err != nil {
			manager.failOverride(name, instance, err)
		}
	}()
}
