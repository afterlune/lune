package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/afterlune/lune/app/extensions/commands/worker"
	"github.com/afterlune/lune/app/internal/host/model"
	"github.com/afterlune/lune/app/internal/host/tool"
)

type ttyAuthorization struct{}
type CommandInputTool struct{ Manager CommandManagerRef }

func (CommandInputTool) Definition() model.FunctionTool {
	return functionDefinition("command_input", "Send one text (up to 4096 bytes), key (enter, tab, escape, backspace, arrows, home, end, pageup, pagedown, ctrl-a through ctrl-z), or resize to an owned terminal at its current revision. Returns the observed screen.", `{"type":"object","properties":{"command_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"text":{"type":"string","maxLength":4096},"key":{"type":"string"},"resize":{"type":"object","properties":{"rows":{"type":"integer"},"cols":{"type":"integer"}},"required":["rows","cols"],"additionalProperties":false}},"required":["command_id","revision"],"additionalProperties":false}`)
}

func (CommandInputTool) SelfBudgetsOutput() bool { return true }

func (CommandInputTool) PrepareAuthorization(ctx context.Context, _ json.RawMessage, mode string, restricted bool) (tool.AuthorizationPrep, error) {
	if restricted || PermissionMode(mode) == PermissionModeReadOnly || tool.ReadOnlyShell(ctx) {
		return tool.AuthorizationPrep{}, errors.New("terminal input unavailable in read-only mode")
	}
	return tool.AuthorizationPrep{}, nil
}

func (CommandInputTool) FinalizeAuthorization(ctx context.Context, _ json.RawMessage, _ tool.AuthorizationPrep) (context.Context, error) {
	return context.WithValue(ctx, ttyAuthorization{}, true), nil
}

func (t CommandInputTool) Run(ctx context.Context, raw json.RawMessage) Result {
	if ctx.Value(ttyAuthorization{}) != true || tool.ReadOnlyShell(ctx) || resolvedMode(ctx) == PermissionModeReadOnly {
		return Result{Err: errors.New("terminal input requires authorization")}
	}
	var a struct {
		ID       string             `json:"command_id"`
		Revision uint64             `json:"revision"`
		Text     string             `json:"text"`
		Key      string             `json:"key"`
		Resize   *tool.TerminalSize `json:"resize"`
	}
	if err := decodeArguments(raw, &a); err != nil {
		return Result{Err: err}
	}
	if a.Key != "" {
		if a.Text != "" || a.Resize != nil {
			return Result{Err: errors.New("send exactly one terminal action")}
		}
		a.Text = terminalKey(a.Key)
		if a.Text == "" {
			return Result{Err: errors.New("unknown terminal key")}
		}
	}
	out, err := t.Manager.Input(ctx, a.ID, worker.Input{Revision: a.Revision, Text: a.Text, Resize: a.Resize})
	if err != nil {
		return Result{Err: err}
	}
	data, cut, n := budgetManagedCommandOutput(ctx, out, commandOutputLimit, false)
	return Result{Output: string(data), Details: &tool.ExecutionDetails{Command: &out, Truncated: cut, OriginalBytes: n}}
}

func terminalKey(key string) string {
	k := strings.ToLower(key)
	if c, ok := strings.CutPrefix(k, "ctrl-"); ok && len(c) == 1 && c[0] >= 'a' && c[0] <= 'z' {
		return string(rune(c[0] - 'a' + 1))
	}
	return map[string]string{"enter": "\r", "escape": "\x1b", "tab": "\t", "backspace": "\x7f", "up": "\x1b[A", "down": "\x1b[B", "right": "\x1b[C", "left": "\x1b[D", "home": "\x1b[H", "end": "\x1b[F", "pageup": "\x1b[5~", "pagedown": "\x1b[6~"}[k]
}
