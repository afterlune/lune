package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/afterlune/lune/app/extensions/mcp"
	core "github.com/afterlune/lune/app/internal/host"
	"github.com/afterlune/lune/app/internal/settings"
)

// MCPController exposes externalized MCP management to the CLI.
type MCPController interface {
	MCPServers() []mcp.ServerStatus
	EnableMCPServer(string) error
	DisableMCPServer(string) error
	AuthenticateMCPServer(context.Context, string) error
}

// CommandController exposes externalized background/foreground command inspection to the CLI.
type CommandController interface {
	ListCommands(ctx context.Context, sessionID string) ([]core.CommandInfo, error)
	ReadCommand(ctx context.Context, sessionID, id string, opts core.CommandReadOptions) (core.CommandOutput, error)
	StopCommand(ctx context.Context, sessionID, id string) (core.CommandOutput, error)
}

// ToolchainController exposes command sandbox toolchain configuration to the CLI.
type ToolchainController interface {
	CommandToolchainPaths() []string
	SetCommandToolchainPaths([]string) error
}

// LaunchOptions configures initial CLI session settings.
type LaunchOptions struct {
	preferences    *settings.Store
	MCP            MCPController
	Commands       CommandController
	Toolchains     ToolchainController
	SessionID      string
	ModelProfile   string
	PermissionMode core.PermissionMode
	PlanMode       bool
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

// RunWithOptions starts the interactive streaming CLI with custom launch options.
func RunWithOptions(client *core.Core, opts LaunchOptions) error {
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	store, err := settings.OpenUser()
	if err != nil {
		fmt.Fprintln(stderr, "Could not open workspace settings:", err)
	} else {
		defer store.Close()
		opts.preferences = store
	}
	return runCoreChatLoopWithOptions(coreCLIApplication{Core: client, mcp: opts.MCP, commands: opts.Commands, toolchains: opts.Toolchains}, bufio.NewReader(stdin), stdout, stderr, startKeyboardInputWatcher, opts)
}
