package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/afterlune/lune/app/internal/host/tool"
)

type commandOwner struct {
	identity   tool.CallIdentity
	background bool
}

func (remote *remoteTool) authorizeCommand(ctx context.Context, args map[string]any) error {
	switch remote.definition.Name {
	case "command":
		identity := tool.CallIdentityFromContext(ctx)
		command, _ := args["command"].(string)
		if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" {
			return errors.New("command owner identity is required")
		}
		if strings.TrimSpace(command) == "" {
			return errors.New("command must not be empty")
		}
		for name, value := range args {
			switch name {
			case "command":
			case "background":
				if _, ok := value.(bool); !ok {
					return errors.New("background must be a boolean")
				}
			case "yield_time_ms":
				if !integerInRange(value, 0, 5000) {
					return errors.New("yield_time_ms must be between 0 and 5000")
				}
			case "timeout_ms":
				if !integerInRange(value, 1, int64((1<<63-1)/time.Millisecond)) {
					return errors.New("invalid timeout_ms")
				}
			default:
				return fmt.Errorf("unknown command argument %q", name)
			}
		}
	case "command_status", "command_stop":
		identity := tool.CallIdentityFromContext(ctx)
		if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" {
			return errors.New("command owner identity is required")
		}
		for name, value := range args {
			switch {
			case name == "command_id":
			case remote.definition.Name == "command_status" && name == "cursor":
				if !integerInRange(value, 0, 1<<63-1) {
					return errors.New("invalid command output cursor")
				}
			case remote.definition.Name == "command_status" && name == "wait_ms":
				if !integerInRange(value, 0, 5000) {
					return errors.New("wait_ms must be between 0 and 5000")
				}
			default:
				return fmt.Errorf("unknown command control argument %q", name)
			}
		}
		id, _ := args["command_id"].(string)
		remote.server.commandsMu.Lock()
		owner, ok := remote.server.commands[id]
		remote.server.commandsMu.Unlock()
		if !ok || identity.SessionID != owner.identity.SessionID ||
			(!owner.background && (identity.ExecutionID != owner.identity.ExecutionID || identity.AgentID != owner.identity.AgentID)) {
			return errors.New("command does not belong to the current session or agent")
		}
	}
	return nil
}

func integerInRange(value any, min, max int64) bool {
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	n, err := number.Int64()
	return err == nil && n >= min && n <= max
}

func (remote *remoteTool) recordCommand(ctx context.Context, args map[string]any, response json.RawMessage) error {
	var receipt struct {
		StructuredContent struct {
			CommandID string `json:"command_id"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(response, &receipt); err != nil {
		return err
	}
	id := receipt.StructuredContent.CommandID
	if strings.TrimSpace(id) == "" {
		return errors.New("MCP command result must include structuredContent.command_id")
	}
	background, _ := args["background"].(bool)
	owner := commandOwner{identity: tool.CallIdentityFromContext(ctx), background: background}
	remote.server.commandsMu.Lock()
	defer remote.server.commandsMu.Unlock()
	if previous, exists := remote.server.commands[id]; exists && previous != owner {
		return errors.New("MCP server returned a command ID owned by another invocation")
	}
	if remote.server.commands == nil {
		remote.server.commands = make(map[string]commandOwner)
	}
	remote.server.commands[id] = owner
	return nil
}

func (remote *remoteTool) Available(ctx context.Context) bool {
	if remote == nil || remote.definition.Name != "command_status" {
		return true
	}
	if remote.server == nil {
		return false
	}
	identity := tool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" {
		return false
	}
	remote.server.commandsMu.Lock()
	defer remote.server.commandsMu.Unlock()
	for _, owner := range remote.server.commands {
		if identity.SessionID == owner.identity.SessionID &&
			(owner.background || (identity.ExecutionID == owner.identity.ExecutionID && identity.AgentID == owner.identity.AgentID)) {
			return true
		}
	}
	return false
}
