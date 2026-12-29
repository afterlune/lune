package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	commandruntime "github.com/afterlune/lune/app/extensions/commands"
	"github.com/afterlune/lune/app/internal/commandlog"
	"github.com/afterlune/lune/app/internal/host/model"
	publictool "github.com/afterlune/lune/app/internal/host/tool"
)

type CommandControlTool struct {
	Manager *commandruntime.Manager
	Stop    bool
	limit   func() publictool.OutputLimit
}
type commandControlArgs struct {
	Find          *string `json:"find"`
	AfterRevision uint64  `json:"after_revision"`
	ID            *string `json:"command_id"`
	Before        string  `json:"before"`
	Cursor        *int64  `json:"cursor"`
	LimitBytes    *int    `json:"limit_bytes"`
	Wait          *int64  `json:"wait_ms"`
}

func (t CommandControlTool) Definition() model.FunctionTool {
	if t.Stop {
		return functionDefinition("command_stop", "Stop a command owned by this agent, or a managed background service in this session. Stopping does not mean it succeeded.", `{"type":"object","properties":{"command_id":{"type":"string"}},"required":["command_id"],"additionalProperties":false}`)
	}
	description := "Omit command_id for readable finished foreground logs, newest first. Pass next_before as before for older IDs. Omit byte cursor for a finished preview. next_cursor follows the prefix, tail_cursor starts the suffix, gap marks lost bytes. find reads one case-sensitive literal match from cursor without waiting. Pass search.next as cursor for the next hit. A null match covers retained bytes only. A start receipt is not completion."
	fields := fmt.Sprintf(`{"type":"object","properties":{"command_id":{"type":"string","minLength":1},"before":{"type":"string"},"cursor":{"type":"integer","minimum":0},"find":{"type":"string","minLength":1,"maxLength":%d},"limit_bytes":{"type":"integer","minimum":4,"maximum":%d},"wait_ms":{"type":"integer","minimum":0,"maximum":5000}`, commandruntime.MaxFindRunes, commandruntime.ReadLimit)
	if t.Manager.Interactive() {
		description += " Terminals use after_revision instead of byte offsets."
		fields += `,"after_revision":{"type":"integer","minimum":0}`
	}
	return functionDefinition("command_status", description, fields+`},"required":[],"additionalProperties":false}`)
}

func (CommandControlTool) selfBudgetsOutput() bool { return true }

// IsConcurrencySafe marks read-only command_status polling safe for parallel
// execution while keeping command_stop exclusive.
func (t CommandControlTool) IsConcurrencySafe(context.Context, json.RawMessage) bool {
	return !t.Stop
}

func (t CommandControlTool) arguments(ctx context.Context, raw json.RawMessage) (commandControlArgs, error) {
	if t.Manager == nil {
		return commandControlArgs{}, errors.New("command manager is unavailable")
	}
	var a *commandControlArgs
	if err := decodeArguments(raw, &a); err != nil {
		return commandControlArgs{}, err
	}
	who := publictool.CallIdentityFromContext(ctx)
	if who.SessionID == "" || who.ExecutionID == "" || who.AgentID == "" {
		return commandControlArgs{}, errors.New("command owner identity is required")
	}
	if a == nil || a.ID != nil && *a.ID == "" {
		return commandControlArgs{}, errors.New("invalid command reference")
	}
	read := a.Find != nil || a.Cursor != nil || a.LimitBytes != nil || a.Wait != nil || a.AfterRevision != 0
	switch {
	case t.Stop && (a.ID == nil || read || a.Before != ""):
		return commandControlArgs{}, errors.New("command_stop accepts only command_id")
	case a.ID == nil && read:
		return commandControlArgs{}, errors.New("reading a log requires command_id")
	case a.ID != nil && a.Before != "":
		return commandControlArgs{}, errors.New("use before alone to list earlier logs")
	}
	return *a, nil
}

func (t CommandControlTool) authorizeCommand(ctx context.Context, raw json.RawMessage) error {
	args, err := t.arguments(ctx, raw)
	if err != nil || args.ID == nil {
		// Reference discovery filters each entry after tool authorization.
		return err
	}
	return t.Manager.AuthorizeControl(ctx, *args.ID, t.Stop)
}

func (t CommandControlTool) Available(ctx context.Context) bool {
	if t.Manager == nil {
		return false
	}
	if t.Stop {
		return true
	}
	identity := publictool.CallIdentityFromContext(ctx)
	if identity.SessionID == "" || identity.ExecutionID == "" || identity.AgentID == "" {
		return false
	}
	// Discovery uses only the command index. The selected record and its
	// transcript origin are checked at authorization and again at dispatch.
	execution := identity.ExecutionID
	if identity.AgentID == "lead" && publictool.InvocationHistoryFromContext(ctx).Binding != "" {
		execution = ""
	}
	return t.Manager.HasReadable(ctx, identity.SessionID, execution, identity.AgentID)
}

func (t CommandControlTool) Run(ctx context.Context, raw json.RawMessage) Result {
	args, err := t.arguments(ctx, raw)
	if err != nil {
		return Result{Err: err}
	}
	var limit publictool.OutputLimit
	if t.limit != nil {
		limit = t.limit()
	}
	if args.ID == nil {
		return t.references(ctx, args.Before, limit)
	}
	var output publictool.CommandOutput
	if t.Stop {
		identity := publictool.CallIdentityFromContext(ctx)
		output, err = t.Manager.Stop(ctx, identity.SessionID, *args.ID, identity.ExecutionID, identity.AgentID)
	} else {
		options := publictool.CommandReadOptions{Wait: time.Second, AfterRevision: args.AfterRevision}
		if args.Find != nil {
			if *args.Find == "" || limit.MaxLines > 0 && len(publictool.SplitOutputLines(*args.Find)) > limit.MaxLines {
				return Result{Err: errors.New("find must be nonempty and fit the line limit")}
			}
			options.Find, options.Wait = *args.Find, 0
		}
		if args.Wait != nil {
			if *args.Wait < 0 || *args.Wait > 5000 {
				return Result{Err: errors.New("wait_ms must be between 0 and 5000")}
			}
			options.Wait = time.Duration(*args.Wait) * time.Millisecond
		}
		if args.LimitBytes != nil {
			if *args.LimitBytes == 0 {
				return Result{Err: errors.New("limit_bytes must be positive")}
			}
			options.LimitBytes = *args.LimitBytes
		}
		if args.Cursor != nil {
			options.Cursor = *args.Cursor
		}
		output, err = t.Manager.ReadStatus(ctx, *args.ID, options)
	}
	if err != nil {
		return Result{Err: err}
	}
	return output.Observation(ctx, limit, args.Cursor != nil || args.LimitBytes != nil)
}

// The command is an identifying excerpt. Output and ownership metadata stay
// behind the authorized, single-command read.
func (t CommandControlTool) references(ctx context.Context, before string, limit publictool.OutputLimit) Result {
	n := 8
	if limit.MaxLines > 0 {
		n = min(n, limit.MaxLines)
	}
	refs, more, err := t.Manager.References(ctx, before, n)
	if err != nil {
		return Result{Err: err}
	}
	type reference struct {
		ID      string                   `json:"command_id"`
		Command string                   `json:"command"`
		Status  publictool.CommandStatus `json:"status"`
		Exit    *int                     `json:"exit_code,omitempty"`
	}
	page := struct {
		Commands   []reference `json:"commands"`
		NextBefore string      `json:"next_before,omitempty"`
	}{Commands: make([]reference, 0, len(refs))}
	for _, info := range refs {
		name, _, _ := strings.Cut(info.Command, "\n")
		if len(name) > 96 {
			name = name[:commandlog.CompletePrefix([]byte(name[:96]))] + "…"
		}
		page.Commands = append(page.Commands, reference{info.ID, name, info.Status, info.ExitCode})
	}
	if more {
		page.NextBefore = refs[len(refs)-1].ID
	}
	data, err := json.Marshal(page)
	if err != nil || len(data) > commandlog.PreviewLimit {
		return Result{Err: errors.New("command references exceed output budget")}
	}
	return Result{Output: string(data)}
}

// CommandManagerRef aliases the command runtime manager used by CommandTool and CommandControlTool.
type CommandManagerRef = *commandruntime.Manager
