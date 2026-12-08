package mcpnotice

import (
	"fmt"
	"strings"

	"github.com/afterlune/lune/internal/terminaltext"
	core "github.com/afterlune/lune/core"
)

func Format(change core.MCPOverrideChange) string {
	server := strings.TrimSpace(terminaltext.Sanitize(change.Server))
	if server == "" {
		return ""
	}
	switch change.Implementation {
	case "builtin":
		switch change.Reason {
		case "startup_failed":
			return fmt.Sprintf("MCP override for %q could not start. Built-in tools are active while Lune retries.", server)
		case "connection_lost":
			return fmt.Sprintf("MCP override for %q lost its connection. Built-in tools are active while Lune reconnects.", server)
		case "disabled":
			return fmt.Sprintf("MCP override for %q was disabled. Built-in tools are active.", server)
		}
	case "mcp":
		if change.Reason == "recovered" {
			return fmt.Sprintf("MCP override for %q recovered. MCP tools are active again.", server)
		}
	}
	return ""
}
