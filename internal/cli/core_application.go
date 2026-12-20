package cli

import (
	"context"
	"errors"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/ext/mcp"
)

type coreCLIApplication struct {
	*core.Core
	mcp MCPController
}

func (a coreCLIApplication) OpenSessionRuntime(ctx context.Context, sessionID string) (cliRuntime, error) {
	return a.Core.OpenSessionRuntime(ctx, sessionID)
}

func (a coreCLIApplication) MCPServers() []mcp.ServerStatus {
	if a.mcp == nil {
		return nil
	}
	return a.mcp.MCPServers()
}

func (a coreCLIApplication) EnableMCPServer(name string) error {
	if a.mcp == nil {
		return errors.New("MCP manager is unavailable")
	}
	return a.mcp.EnableMCPServer(name)
}

func (a coreCLIApplication) DisableMCPServer(name string) error {
	if a.mcp == nil {
		return errors.New("MCP manager is unavailable")
	}
	return a.mcp.DisableMCPServer(name)
}

func (a coreCLIApplication) AuthenticateMCPServer(ctx context.Context, name string) error {
	if a.mcp == nil {
		return errors.New("MCP manager is unavailable")
	}
	return a.mcp.AuthenticateMCPServer(ctx, name)
}

var _ cliCore = coreCLIApplication{}
