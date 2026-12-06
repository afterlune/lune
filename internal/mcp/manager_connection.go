package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	projectconfig "github.com/afterlune/luneCore/internal/config"
	"github.com/afterlune/luneCore/internal/model"
	"github.com/afterlune/luneCore/internal/tool"
)

func (manager *Manager) connect(name string) error {
	return manager.connectServer(context.Background(), name, false)
}

func (manager *Manager) reconnect(name string) error {
	return manager.connectServer(context.Background(), name, true)
}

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
		return errors.New("MCP server is disabled or its connection attempt was invalidated")
	}
	if err := ctx.Err(); err != nil {
		manager.mu.Unlock()
		return err
	}
	existing := manager.instances[name]
	if existing != nil {
		stdio, isStdio := existing.client.(*stdioTransport)
		if !force && (!isStdio || stdio.Alive()) {
			manager.mu.Unlock()
			return nil
		}
		delete(manager.instances, name)
		manager.cancelHostOperationsLocked(existing)
		manager.unregister(existing)
	}
	config, exists := manager.servers[name]
	manager.connecting[name] = cancel
	manager.mu.Unlock()
	defer func() { manager.mu.Lock(); delete(manager.connecting, name); manager.mu.Unlock() }()
	if existing != nil {
		existing.hostOperationsWG.Wait()
		if old, ok := existing.client.(*stdioTransport); ok {
			err := old.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			select {
			case <-old.processDone:
			default:
				return err
			}
		} else {
			_ = existing.client.Close()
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
	instance := &serverInstance{client: client, config: config, owner: manager, hostOperations: make(map[uint64]context.CancelCauseFunc)}
	tools, err := manager.listTools(ctx, name, instance)
	if err != nil {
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
		return errors.New("MCP connection attempt was invalidated")
	}
	registered := make([]*remoteTool, 0, len(tools))
	for _, remote := range tools {
		remote.server = instance
		metadata := model.ToolMetadata{Category: instance.category, PermissionClass: model.ToolPermissionNetwork, ReadOnly: remote.readOnly}
		if err := manager.registry.Register(tool.ToolRegistration{Tool: remote, Metadata: metadata}); err != nil {
			for _, registeredTool := range registered {
				manager.registry.Unregister(registeredTool.registeredID)
			}
			manager.mu.Unlock()
			_ = client.Close()
			return fmt.Errorf("register MCP tool %q: %w", remote.remoteName, err)
		}
		registered = append(registered, remote)
	}
	manager.instances[name] = instance
	if force {
		manager.enabled[name] = true
	}
	delete(manager.errors, name)
	manager.mu.Unlock()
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

func (manager *Manager) unregister(instance *serverInstance) {
	if instance == nil {
		return
	}
	for _, remote := range instance.tools {
		manager.registry.Unregister(remote.registeredID)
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
