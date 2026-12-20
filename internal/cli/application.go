package cli

import (
	"bufio"
	"context"
	"io"
	"os"

	core "github.com/afterlune/lune/core"
	"github.com/afterlune/lune/ext/mcp"
)

// MCPController exposes externalized MCP management to the CLI.
type MCPController interface {
	MCPServers() []mcp.ServerStatus
	EnableMCPServer(string) error
	DisableMCPServer(string) error
	AuthenticateMCPServer(context.Context, string) error
}

// LaunchOptions configures initial CLI session settings.
type LaunchOptions struct {
	MCP            MCPController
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
	return runCoreChatLoopWithOptions(coreCLIApplication{Core: client, mcp: opts.MCP}, bufio.NewReader(stdin), stdout, stderr, startKeyboardInputWatcher, opts)
}
