package mcpnotice

import (
	"testing"

	"github.com/afterlune/lune/app/extensions/mcp"
)

func TestFormat(t *testing.T) {
	for _, test := range []struct {
		name  string
		input mcp.OverrideChange
		want  string
	}{
		{"startup fallback", mcp.OverrideChange{Server: "search", Implementation: "builtin", Reason: "startup_failed"}, `MCP override for "search" could not start. Built-in tools are active while Lune retries.`},
		{"connection fallback", mcp.OverrideChange{Server: "search", Implementation: "builtin", Reason: "connection_lost"}, `MCP override for "search" lost its connection. Built-in tools are active while Lune reconnects.`},
		{"recovered", mcp.OverrideChange{Server: "search", Implementation: "mcp", Reason: "recovered"}, `MCP override for "search" recovered. MCP tools are active again.`},
		{"unknown event", mcp.OverrideChange{Server: "search", Implementation: "builtin", Reason: "unknown"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Format(test.input); got != test.want {
				t.Fatalf("Format() = %q, want %q", got, test.want)
			}
		})
	}
}
