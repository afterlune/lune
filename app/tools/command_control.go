package tools

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	commandruntime "github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type CommandControlTool struct {
	Manager *commandruntime.Manager
	Stop    bool
}
type commandControlArgs struct {
	AfterRevision uint64 `json:"after_revision"`
	ID            string `json:"command_id"`
	Cursor        int64  `json:"cursor"`
	Wait          *int64 `json:"wait_ms"`
}

func (t CommandControlTool) Definition() model.FunctionTool {
	if t.Stop {
		return functionDefinition("command_stop", "Stop a command owned by this agent, or a managed background service in this session. Stopping does not mean it succeeded.", `{"type":"object","properties":{"command_id":{"type":"string"}},"required":["command_id"],"additionalProperties":false}`)
	}
	if t.Manager.Interactive() {
		return functionDefinition("command_status", "Read output from a byte cursor or observe the current terminal screen. Wait for a new screen with after_revision. A start receipt is not completion.", `{"type":"object","properties":{"command_id":{"type":"string"},"cursor":{"type":"integer","minimum":0},"after_revision":{"type":"integer","minimum":0},"wait_ms":{"type":"integer","minimum":0,"maximum":5000}},"required":["command_id"],"additionalProperties":false}`)
	}
	return functionDefinition("command_status", "Read this agent's command, or a managed background service in this session, from a byte cursor; wait up to 5 seconds. A start receipt is not completion.", `{"type":"object","properties":{"command_id":{"type":"string"},"cursor":{"type":"integer","minimum":0,"description":"Byte offset into saved output; defaults to 0"},"wait_ms":{"type":"integer","minimum":0,"maximum":5000,"description":"Maximum wait; defaults to 1000 ms"}},"required":["command_id"],"additionalProperties":false}`)
}

func (CommandControlTool) selfBudgetsOutput() bool { return true }

// IsConcurrencySafe marks read-only command_status polling safe for parallel
// execution while keeping command_stop exclusive.
func (t CommandControlTool) IsConcurrencySafe(context.Context, json.RawMessage) bool {
	return !t.Stop
}

func (t CommandControlTool) authorizeCommand(ctx context.Context, raw json.RawMessage) error {
	var args commandControlArgs
	if err := decodeArguments(raw, &args); err != nil {
		return err
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" {
		return errors.New("command owner identity is required")
	}
	_, err := t.Manager.Read(ctx, identity.SessionID, args.ID, identity.ExecutionID, identity.AgentID, publictool.CommandReadOptions{})
	return err
}

func (t CommandControlTool) Available(ctx context.Context) bool {
	if t.Stop {
		return true
	}
	if t.Manager == nil {
		return false
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" {
		return false
	}
	return t.Manager.HasReadable(ctx, identity.SessionID, identity.ExecutionID, identity.AgentID)
}

func (t CommandControlTool) Run(ctx context.Context, raw json.RawMessage) Result {
	var args commandControlArgs
	if err := decodeArguments(raw, &args); err != nil {
		return Result{Err: err}
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" {
		return Result{Err: errors.New("command owner identity is required")}
	}
	var output publictool.CommandOutput
	var err error
	if t.Stop {
		output, err = t.Manager.Stop(ctx, identity.SessionID, args.ID, identity.ExecutionID, identity.AgentID)
	} else {
		wait := time.Second
		if args.Wait != nil {
			if *args.Wait < 0 || *args.Wait > 5000 {
				return Result{Err: errors.New("wait_ms must be between 0 and 5000")}
			}
			wait = time.Duration(*args.Wait) * time.Millisecond
		}
		output, err = t.Manager.Read(ctx, identity.SessionID, args.ID, identity.ExecutionID, identity.AgentID, publictool.CommandReadOptions{Cursor: args.Cursor, Wait: wait, AfterRevision: args.AfterRevision})
	}
	if err != nil {
		return Result{Err: err}
	}
	snapshot, readErr := t.Manager.Read(ctx, identity.SessionID, args.ID, identity.ExecutionID, identity.AgentID, publictool.CommandReadOptions{})
	if readErr != nil {
		snapshot = output
	}
	modelOutput, truncated, origBytes := publictool.BudgetManagedCommandOutput(ctx, output, publictool.OutputLimit{}, false)
	return Result{
		Output:  string(modelOutput),
		Details: &publictool.ExecutionDetails{Command: &snapshot, Truncated: truncated, OriginalBytes: origBytes},
	}
}

// CommandManagerRef aliases the command runtime manager used by CommandTool and CommandControlTool.
type CommandManagerRef = *commandruntime.Manager
