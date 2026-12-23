package cli

import (
	"context"
	"errors"

	"github.com/afterlune/lune/app/extensions/mcp"
	core "github.com/afterlune/lune/app/internal/host"
)

type coreCLIApplication struct {
	*core.Core
	mcp        MCPController
	commands   CommandController
	toolchains ToolchainController
}

func (a coreCLIApplication) OpenSessionRuntime(ctx context.Context, sessionID string) (cliRuntime, error) {
	sr, err := a.Core.OpenSessionRuntime(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return cliSessionRuntime{SessionRuntime: sr, sessionID: sessionID, commands: a.commands}, nil
}

type cliSessionRuntime struct {
	*core.SessionRuntime
	sessionID string
	commands  CommandController
}

func (r cliSessionRuntime) ListCommands(ctx context.Context) ([]core.CommandInfo, error) {
	if r.commands == nil {
		return nil, nil
	}
	return r.commands.ListCommands(ctx, r.sessionID)
}

func (r cliSessionRuntime) ReadCommand(ctx context.Context, id string, opts core.CommandReadOptions) (core.CommandOutput, error) {
	if r.commands == nil {
		return core.CommandOutput{}, errors.New("command manager is unavailable")
	}
	return r.commands.ReadCommand(ctx, r.sessionID, id, opts)
}

func (r cliSessionRuntime) StopCommand(ctx context.Context, id string) (core.CommandOutput, error) {
	if r.commands == nil {
		return core.CommandOutput{}, errors.New("command manager is unavailable")
	}
	return r.commands.StopCommand(ctx, r.sessionID, id)
}

func (a coreCLIApplication) CommandToolchainPaths() []string {
	if a.toolchains == nil {
		return nil
	}
	return a.toolchains.CommandToolchainPaths()
}

func (a coreCLIApplication) SetCommandToolchainPaths(paths []string) error {
	if a.toolchains == nil {
		return errors.New("toolchain configuration is unavailable")
	}
	return a.toolchains.SetCommandToolchainPaths(paths)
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
