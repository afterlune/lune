// Package mcp connects host-configured MCP servers to a tool registry.
package mcp

import (
	"context"
	"encoding/json"
	"log/slog"

	projectconfig "github.com/afterlune/lune/core/internal/config"
	adapter "github.com/afterlune/lune/core/internal/mcp"
	"github.com/afterlune/lune/core/tool"
)

type (
	Manager                 = adapter.Manager
	ServerConfig            = projectconfig.MCPServerConfig
	Transport               = projectconfig.MCPTransport
	ServerStatus            = adapter.ServerStatus
	Limits                  = adapter.Limits
	Prompt                  = adapter.Prompt
	PromptArgument          = adapter.PromptArgument
	PromptResult            = adapter.PromptResult
	Resource                = adapter.Resource
	ResourceTemplate        = adapter.ResourceTemplate
	BrowserOpener           = adapter.BrowserOpener
	CredentialStorage       = adapter.CredentialStorage
	KeyringStorage          = adapter.KeyringStorage
	MemoryCredentialStorage = adapter.MemoryCredentialStorage
	SystemBrowserOpener     = adapter.SystemBrowserOpener
	HeadlessBrowserOpener   = adapter.HeadlessBrowserOpener
)

const (
	Stdio          = projectconfig.MCPTransportStdio
	StreamableHTTP = projectconfig.MCPTransportStreamableHTTP
)

var (
	ErrServerLifecycleChanged = adapter.ErrServerLifecycleChanged
	ErrAuthorizationRequired  = adapter.ErrAuthorizationRequired
	ErrCredentialNotFound     = adapter.ErrCredentialNotFound
)

func NewMemoryCredentialStorage() *MemoryCredentialStorage {
	return adapter.NewMemoryCredentialStorage()
}

// ToolRegistry atomically publishes or revokes a source's tools. Empty groups
// must be accepted even when the source has no registered tools.
type ToolRegistry interface {
	ReplaceToolGroup(source string, registrations []tool.Registration) error
}

type Options struct {
	Workspace          string
	StateDir           string
	Servers            map[string]ServerConfig
	Tools              ToolRegistry
	Limits             Limits
	RestoreEnabled     bool
	Logger             *slog.Logger
	RequestInteraction func(context.Context, string, string, json.RawMessage) (json.RawMessage, error)
	Browser            BrowserOpener
	Credentials        CredentialStorage
}

// New constructs a manager. The host enables servers explicitly or calls
// RestoreEnabled to reconnect servers from the configured state directory.
// Close the manager before closing its tool registry.
func New(options Options) (*Manager, error) {
	var replaceTools func(string, []tool.Registration) error
	if options.Tools != nil {
		replaceTools = options.Tools.ReplaceToolGroup
	}
	return adapter.NewManager(adapter.Options{
		Workspace: options.Workspace, StateDir: options.StateDir, Servers: options.Servers,
		Limits: options.Limits, RestoreEnabled: options.RestoreEnabled, Logger: options.Logger,
		ReplaceTools: replaceTools, RequestInteraction: options.RequestInteraction,
		Browser: options.Browser, Credentials: options.Credentials,
	})
}
