package mcpnotice

import (
	"testing"

	core "github.com/afterlune/lune/core"
)

func TestFormat(t *testing.T) {
	for _, test := range []struct {
		name  string
		input core.MCPOverrideChange
		want  string
	}{
		{"startup fallback", core.MCPOverrideChange{Server: "search", Implementation: "builtin", Reason: "startup_failed"}, `MCP override for "search" could not start. Built-in tools are active while Lune retries.`},
		{"connection fallback", core.MCPOverrideChange{Server: "search", Implementation: "builtin", Reason: "connection_lost"}, `MCP override for "search" lost its connection. Built-in tools are active while Lune reconnects.`},
		{"recovered", core.MCPOverrideChange{Server: "search", Implementation: "mcp", Reason: "recovered"}, `MCP override for "search" recovered. MCP tools are active again.`},
		{"unknown event", core.MCPOverrideChange{Server: "search", Implementation: "builtin", Reason: "unknown"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Format(test.input); got != test.want {
				t.Fatalf("Format() = %q, want %q", got, test.want)
			}
		})
	}
}
