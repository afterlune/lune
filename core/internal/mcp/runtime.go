package mcp

import (
	"github.com/afterlune/lune/core/internal/mcpapi"
	"github.com/afterlune/lune/core/tool"
)

// NewForRuntime wires the adapter into the legacy Core constructor.
func NewForRuntime(options mcpapi.Options, replaceTools func(string, []tool.Registration) error) (mcpapi.Manager, error) {
	return NewManager(Options{
		Workspace: options.Workspace, StateDir: options.StateDir, RestoreEnabled: options.RestoreEnabled,
		restoreEngramByDefault: true,
		Logger:                 options.Logger, Servers: options.Servers, Limits: options.Limits, ReplaceTools: replaceTools,
		ReplaceToolOverrides: options.ReplaceToolOverrides,
		OnOverrideChange:     options.OnOverrideChange,
		RequestInteraction:   options.RequestInteraction, Browser: options.Browser, Credentials: options.Credentials,
	})
}
