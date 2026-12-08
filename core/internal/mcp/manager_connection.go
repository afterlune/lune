package mcp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	"github.com/afterlune/lune/core/internal/model"
	publictool "github.com/afterlune/lune/core/tool"
)

func (manager *Manager) connectServer(ctx context.Context, name string, force bool) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	manager.mu.Lock()
	generation := manager.generations[name]
	manager.mu.Unlock()
	select {
	case manager.connectGate <- struct{}{}:
		defer func() { <-manager.connectGate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	manager.mu.Lock()
	if manager.closed || manager.generations[name] != generation || (!force && !manager.enabled[name]) {
		manager.mu.Unlock()
		return ErrServerLifecycleChanged
	}
	if err := ctx.Err(); err != nil {
		manager.mu.Unlock()
		return err
	}
	existing := manager.instances[name]
	oldStdio, isStdio := instanceClient(existing).(*stdioTransport)
	if existing != nil && !force && (!isStdio || oldStdio.Alive()) {
		manager.mu.Unlock()
		return nil
	}
	if isStdio {
		// Stop the old subprocess before starting a replacement. Retain its
		// registered tools so a later call can retry discovery after a failure.
		existing.retiring = true
		manager.cancelHostOperationsLocked(existing)
	}
	config, exists := manager.servers[name]
	manager.connecting[name] = cancel
	manager.mu.Unlock()
	defer func() { manager.mu.Lock(); delete(manager.connecting, name); manager.mu.Unlock() }()
	if isStdio {
		existing.hostOperationsWG.Wait()
		err := oldStdio.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-oldStdio.processDone:
		default:
			return err
		}
	}
	if !exists {
		return fmt.Errorf("unknown MCP server %q", name)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var client transport
	switch config.Transport {
	case projectconfig.MCPTransportStdio:
		started, err := startStdio(config, manager.workspace)
		if err != nil {
			return err
		}
		client = started
	case projectconfig.MCPTransportStreamableHTTP:
		client = newHTTPTransport(name, config, manager.browser, manager.credentials)
	default:
		return fmt.Errorf("MCP server %q has unsupported transport %q", name, config.Transport)
	}
	instance := &serverInstance{identity: rand.Text(), client: client, config: config, owner: manager, hostOperations: make(map[uint64]context.CancelCauseFunc)}
	tools, err := manager.listTools(ctx, name, instance)
	if err != nil {
		_ = client.Close()
		return err
	}
	if err := validateToolOverrides(name, config, tools); err != nil {
		_ = client.Close()
		return err
	}
	instance.category = mcpServerCategory(name, tools)
	instance.tools = tools
	manager.mu.Lock()
	if manager.closed || manager.generations[name] != generation || ctx.Err() != nil {
		manager.mu.Unlock()
		_ = client.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrServerLifecycleChanged
	}
	registrations := make([]publictool.Registration, 0, len(tools))
	for _, remote := range tools {
		remote.server = instance
		registrations = append(registrations, publictool.Registration{Tool: remote, Metadata: publictool.Metadata{
			Category: publictool.Category(instance.category), PermissionClass: publictool.PermissionNetwork, ReadOnly: remote.readOnly,
		}})
	}
	source := manager.toolSource(name)
	var registerErr error
	if len(config.ToolOverrides) > 0 {
		registerErr = manager.replaceToolOverrides(name, source, registrations)
	} else {
		registerErr = manager.replaceTools(source, registrations)
	}
	if registerErr != nil {
		manager.mu.Unlock()
		_ = client.Close()
		return fmt.Errorf("register MCP tools for %q: %w", name, errors.Join(errOverrideRegistration, registerErr))
	}
	manager.cancelHostOperationsLocked(existing)
	manager.instances[name] = instance
	if force {
		manager.enabled[name] = true
	}
	delete(manager.errors, name)
	if len(config.ToolOverrides) > 0 {
		_, recovering := manager.retrying[name]
		manager.stopRetryLocked(name)
		if recovering {
			manager.reportOverrideLocked(name, config, "mcp", "recovered")
		}
		if stdio, ok := client.(*stdioTransport); ok {
			manager.watchOverrideLocked(name, instance, stdio)
		}
	}
	manager.mu.Unlock()
	if existing != nil && !isStdio {
		existing.hostOperationsWG.Wait()
		_ = existing.client.Close()
	}
	return nil
}

func instanceClient(instance *serverInstance) transport {
	if instance == nil {
		return nil
	}
	return instance.client
}

func (manager *Manager) Authorize(ctx context.Context, name string) error {
	manager.mu.Lock()
	config, exists := manager.servers[name]
	instance := manager.instances[name]
	manager.mu.Unlock()
	if !exists {
		return fmt.Errorf("unknown MCP server %q", name)
	}
	if config.Transport != projectconfig.MCPTransportStreamableHTTP {
		return errors.New("OAuth authorization is only available for Streamable HTTP servers")
	}
	var client *httpTransport
	if instance != nil {
		client, _ = instance.client.(*httpTransport)
	}
	if client == nil {
		client = newHTTPTransport(name, config, manager.browser, manager.credentials)
	}
	return client.Authorize(ctx)
}

func (manager *Manager) unregister(name string, instance *serverInstance) {
	if instance == nil || len(instance.tools) == 0 {
		return
	}
	var err error
	if len(instance.config.ToolOverrides) > 0 {
		err = manager.replaceToolOverrides(name, manager.toolSource(name), nil)
	} else {
		err = manager.replaceTools(manager.toolSource(name), nil)
	}
	if err != nil {
		manager.logger.Warn("unregister MCP tools", "server", name, "error", err)
	}
}

func mcpCategoryName(serverName string) string {
	return "mcp:" + strings.TrimSpace(serverName)
}

func mcpServerCategory(serverName string, tools []*remoteTool) model.ToolCategory {
	name := mcpCategoryName(serverName)
	if len(tools) == 0 {
		return model.ToolCategory{
			Name:        name,
			Description: fmt.Sprintf("MCP server %q (0 tools).", serverName),
		}
	}
	unit := "tools"
	if len(tools) == 1 {
		unit = "tool"
	}
	const maxPreviewTools = 6
	const maxPreviewChars = 140
	var preview strings.Builder
	included := 0
	for _, remote := range tools {
		if included >= maxPreviewTools {
			break
		}
		if included > 0 && preview.Len()+2+len(remote.remoteName) > maxPreviewChars {
			break
		}
		if included > 0 {
			preview.WriteString(", ")
		}
		preview.WriteString(remote.remoteName)
		included++
	}
	if included < len(tools) {
		preview.WriteString(", ...")
	}
	return model.ToolCategory{
		Name:        name,
		Description: fmt.Sprintf("MCP server %q (%d %s): %s.", serverName, len(tools), unit, preview.String()),
	}
}
